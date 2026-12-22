# Design

## Goals

The priorities are ordered:

1. **Binary compatibility with SQLite 3.54.1 database files.** Applications can
   move a database between this engine and the C library without a dump and
   reload. The file is the compatibility contract.
2. **Performance.** Target the range of a CGO SQLite build, not a naive
   portable implementation. The implementation is pure Go and has no cgo, so
   there is no call boundary and no API marshalling in the hot path.
3. **Functional compatibility with SQLite 3.54.1.** Match SQL semantics and
   observable behavior. Document every accepted difference.
4. **`database/sql` driver support.** Register a driver with the standard
   execution, query, prepare, transaction and context interfaces.

The code runs on Linux, macOS, Windows and z/OS. The implementation covers the
binary format, the driver, the SQL surface and the write paths.

The SQLite C source in `~/Downloads/sqlite-src-3540100` is a reference for the
file format and for observable behavior. The Go code is an independent
implementation. It does not transcribe C functions, data structures or control
flow.

## Why a separate project

The project optimizes for file compatibility, not for a private storage format.
A database written here must open in the C library, and a database written by
the C library must read here. That constraint drives every storage decision.

## Layout

| Path | Role |
|---|---|
| `pager.go` | Header, page reads, WAL overlay, file lifetime |
| `pager_cache.go` | Byte budgeted LRU of immutable page images |
| `btree.go`, `index.go` | Table and index traversal |
| `record.go` | Record and varint codec |
| `schema.go` | Schema table, CREATE TABLE parser |
| `wal.go` | Read side of a SQLite write-ahead log |
| `wal_write.go` | WAL append, checksums, salt and refresh |
| `wal_checkpoint.go` | WAL to main-file checkpoint |
| `journal.go` | Rollback journal write, replay, hot journal recovery |
| `writer.go` | Write transaction, page allocator, table insert and splits |
| `create.go` | New database image |
| `query.go` | Small SELECT parser, expression evaluator and Rows |
| `planner.go` | Index selection for a simple WHERE and ORDER BY |
| `group_query.go` | Aggregates, GROUP BY, HAVING and DISTINCT |
| `join_query.go` | Nested-loop joins and LEFT NULL extension |
| `subquery.go` | Non-correlated subquery expansion |
| `row.go` | Row fetch by rowid |
| `update.go` | UPDATE and DELETE plans and execution |
| `index_meta.go` | Secondary index schema and CREATE INDEX |
| `index_write.go` | Index b-tree reads, writes, splits and rebuilds |
| `trigger.go` | Trigger schema, parsing, NEW/OLD substitution and firing |
| `sql.go` | Small SQL front end for CREATE, INSERT, UPDATE and DELETE |
| `driver.go` | database/sql driver |
| `dump.go` | SQL dump |

The reader and the writer both operate on SQLite page images. The write side,
the cache, the journal writer and the SQL front end were built for this module.
A page image here is a SQLite page, not a private format.

## File format decisions

The target is SQLite 3.54.1. A new file writes the exact 100-byte header,
schema format 4, UTF-8 text encoding, rollback journal versions, and the
library version number 3054001. SQLite accepts a new file with an empty schema
table on page 1.

Page 1 holds the database header and the root of `sqlite_schema`. The b-tree
header begins at offset 100. Every other page begins with its b-tree header at
offset 0.

The write path implements the table b-tree rules:

- a leaf cell stores a payload length varint, a rowid varint, the local payload
  and an overflow pointer when the payload does not fit;
- an interior cell stores a left child page and the largest rowid in that
  child;
- a split propagates the largest rowid of the left page to the parent;
- a root split copies the old root to a new page and turns the root into an
  interior page, which also works for page 1 because only the b-tree area
  moves.

The local payload size follows SQLite's `maxLocal` and `minLocal` formulas, so
a large value spills in the same places a C build would spill it. A record
uses the smallest integer serial type that holds the value, and 0 and 1 use the
extra serial types 8 and 9.

## Transactions

A write transaction holds the `DB` lock. It copies each page it changes into a
transaction page map, keeps the original image of every changed page, and
assembles a rollback journal at commit. The commit order is:

1. write the complete journal, with a zero checksum seed;
2. sync the journal;
3. write every dirty page;
4. sync the database;
5. delete the journal.

The journal reader also validates the checksummed form SQLite writes, so it can
recover a journal left by a crash in the C library. A commit is the point where
the journal is removed, matching SQLite's rollback journal semantics.

The journal is assembled in memory. That costs one copy of every changed page,
which is fine for ordinary transactions and avoids a small write per page. A
future change can stream the journal for a transaction that touches a large
fraction of a very large file.

## Caching

The read cache is an LRU with a byte budget, 32 MiB by default and at least 16
pages. It stores immutable page images. Cursors hold a slice from the cache, so
a sequential scan does not allocate a page buffer per page. The writer copies a
page before changing it, so the cache is never mutated.

A write transaction keeps a second map of parsed b-tree pages. An insert walks
the tree once per transaction and reuses the parsed nodes on later inserts. The
cache is dropped on commit and rollback.

The per-table next-rowid cache removes a right-edge descent from every automatic
insert. A batch of 1000 inserts walks the tree for the rowid only once.

## Deletion and freelist reuse

A delete removes the leaf cell, reclaims its overflow chain, and repairs the
parent separator when the child's largest rowid changes. A child that becomes
empty is removed from its parent and added to the freelist. Interior pages may
stay underfull; SQLite accepts that, and a later insert can split them again.

The freelist uses SQLite's on-disk trunk format. The allocator takes a leaf from
the first trunk, or the trunk itself when it has no leaves. A freed page becomes
a new trunk when the first trunk is full. The header's first-trunk page and
total free-page count stay current, so `PRAGMA integrity_check` and
`PRAGMA freelist_count` agree with the C library.

DELETE removes an index entry from its leaf page. The leaf is written even when
it becomes empty: its parent separator is a live entry, not a copy of the
child's first key, so dropping the empty child would delete that entry and
leave pages unreachable. Keeping empty leaves makes deletion simple and safe;
new inserts can use them again. The z/OS creation path closes the file after the open that creates and tags it,
sets `system.filetag` to binary, and reopens the handle. Opening the file again
is what makes the tag visible to the handle and to the later `checkDBFileTag`.
The benchmark suite is part of the repository. `BenchmarkInsertBatch` commits
once per 1000 rows, so it includes the journal and fsync cost, while
`BenchmarkScan` walks 20000 rows through the public scan API. Treat a result on
a different host or filesystem as a separate baseline. `TestPageSizes` checks
the writer and reader at every SQLite page size, including 65536 bytes where
the cell content offset uses the zero-means-65536 encoding.

`PRAGMA max_page_count` limits the header page count. A value below the current
page count is raised to it, as SQLite does. A commit checks the final page count
after the free-tail trim and returns `ErrFull` before writing if the limit is
exceeded. The default is 1,073,741,823 pages.

A database header's page count is the logical extent. The physical file can be
larger, for example after a sparse truncate or a stale tail. Page allocation
starts from the header count, so a new page is written inside the logical
database; `PRAGMA page_count` reports the same header value. All offsets are
64-bit, so a file larger than 2 GiB opens and reads normally.

On z/OS Go opens a new file as text (CCSID 819), and an automatic conversion
would corrupt binary pages. `prepareDBFile` writes `system.filetag` with CCSID
0xFFFF and no text flag before the header is written. `checkDBFileTag` rejects
a text-tagged file at open with a `chtag -b` instruction. A platform without the
extended attribute calls, or without z/OS, leaves the hooks as no-ops.

Windows takes a whole-file range lock with `LockFileEx` from offset zero over
the largest range. A reader uses a shared lock and a writer an exclusive lock,
both with `LOCKFILE_FAIL_IMMEDIATELY`; a violation becomes `ErrLocked`, the same
as a Unix `F_SETLK` failure. The in-process path lock still keeps two handles in
one process from overlapping.

The driver implements the complete optional surface of `database/sql/driver`:
context prepare, context begin with isolation validation, deprecated exec and
query fallbacks, session reset, connection validation, named-value conversion
and rows-next-result-set. Compile-time assertions in the driver file keep the
interface list honest.

SQL transaction control is reachable from every API. `DB.ExecArgs` and a `*Tx`
accept `BEGIN`, `COMMIT`, `END`, `ROLLBACK`, `SAVEPOINT`, `RELEASE` and
`ROLLBACK TO`, so a statement string that a caller already owns behaves as it
does in SQLite, and releasing the outermost savepoint of an implicit transaction
commits it. Through `database/sql` the driver refuses a SQL `BEGIN`, `COMMIT` or
bare `ROLLBACK` with a hint to use `Begin`/`Commit`/`Rollback`, because the
connection pool cannot know which connection holds the transaction, and it
allows `SAVEPOINT`, `RELEASE` and `ROLLBACK TO` inside a `*sql.Tx`.

The `database/sql` rows implement the column type interfaces. A result carries
no declared types, so the driver reports the storage class of the first non-NULL
value in each column and the matching Go scan type. A column with no non-NULL
value reports NULL and `any`. The statement implements the context interfaces,
and a cancelled context is rejected before a query starts.

`PRAGMA foreign_key_list` reads the REFERENCES clauses collected while parsing
the table. Table-level clauses are listed first, matching SQLite's id order, and
each child column is one row. Connection settings such as `cache_size`,
`synchronous`, `temp_store`, `busy_timeout`, `mmap_size`,
`journal_size_limit`, `locking_mode` and `foreign_keys` are held on the
connection and round-trip; they do not change the storage engine here.
`optimize` and `incremental_vacuum` are accepted as no-ops.

`PRAGMA wal_checkpoint` parses PASSIVE, FULL, RESTART or TRUNCATE and reports
`busy`, `log` and `checkpointed`. All modes use the same full checkpoint here:
the log is copied, trimmed to zero bytes and kept, so the database stays in
write-ahead log mode. A connection that cannot take the write
lock returns `busy=1` with the current log frame count instead of blocking. The
query path handles this pragma before taking the shared read lock, because the
checkpoint itself needs the exclusive lock.

A checkpoint copies the WAL pages into the main file, truncates the log to zero
bytes and then runs the same free-tail trim with a small write transaction that
is built directly because the checkpoint already holds the database, file and
path locks. The trim commits through the rollback journal, so the main file gets
the lower page count and a truncated tail. The database stays in write-ahead log
mode: an empty log stays attached, and only `PRAGMA journal_mode=delete` removes
it. An automatic checkpoint uses the same path.

An AUTOINCREMENT table keeps its high-water mark in `sqlite_sequence`. The
next automatic rowid is one more than the larger of the table's maximum rowid
and the stored sequence, so a deleted rowid is not reused. An explicit rowid
raises the sequence only when it is larger. A new AUTOINCREMENT table creates
`sqlite_sequence(name,seq)` through the normal table path; an existing SQLite
table already has it.

A generated column is computed from the row values on every INSERT and UPDATE.
A VIRTUAL column has no record slot, so the record writer selects only
`RecordSlots` and the reader maps the slots back to declaration order and
evaluates the expression. A STORED column is written to the record and read
directly. The expression is parsed and resolved against the table, with
aggregates and generated primary keys refused.

A parent delete applies the ON DELETE action for every matching child row:
CASCADE deletes the child, SET NULL clears its key columns and SET DEFAULT
applies the declared default. A parent key update runs after the new parent row
is stored, then CASCADE copies the new key into each child, or SET NULL/SET
DEFAULT rewrites the child columns. Matching rows are collected before any
change so the scan is not disturbed. A WITHOUT ROWID child uses its primary key
for the delete or update: CASCADE deletes the old row or rekeys it, and SET
NULL/SET DEFAULT replace the child key columns. The same child scan and
deferred application apply to both storage shapes.

A foreign key declared DEFERRABLE INITIALLY DEFERRED skips its child check until
COMMIT. The commit scans every table with deferred keys and validates each row
against its parent from the uncommitted transaction state. Immediate keys keep
the per-statement checks. A deferred parent action with NO ACTION also waits for
COMMIT instead of failing during the parent write.

DROP TRIGGER removes the schema row and the trigger from its table and global
lists. REINDEX rebuilds the selected index, all indexes of a table, or every
index through the normal reset-and-insert path.

UPSERT splits the ON CONFLICT clause from the INSERT text before parsing the
VALUES list. A conflict finds the rowid or the first matching unique-index entry,
then either skips the row or runs a normal UPDATE with `excluded.column`
replaced by SQL literals from the rejected row. The optional DO UPDATE WHERE
clause is appended to the update predicate.

`UPDATE OR IGNORE` preflights rowid and unique conflicts and skips the row.
`UPDATE OR REPLACE` deletes the conflicting row before applying the update.
The WITHOUT ROWID path compares primary keys and replaces the conflicting row.
`UPDATE OR ABORT` keeps the normal error behavior.

A recursive CTE with a seed UNION step runs the seed, materialises the current
round as a SELECT of SQL literals, and executes each step against that derived
table. UNION keeps a seen set and UNION ALL appends every round. The loop stops
when a round is empty or after 10,000 rounds. Quoted aliases are unquoted before
they become derived-table column names.

UPDATE FROM resolves SET and WHERE against a two-relation layout, then scans the
target and, for each target row, finds the first matching source row. The new
target values are collected before any row is written, and the normal update path
handles indexes, constraints, triggers and foreign keys. Rowid assignment and
view UPDATE FROM are refused.

RETURNING is split from the DML text before statement execution. The prepared
returning expressions are evaluated for each inserted or updated row, or for the
old row on DELETE. The rowid alias is filled into returned values. The query
path opens a transaction, executes the DML, commits and returns the collected
rows; an explicit transaction uses the same state without committing.

The window value functions evaluate their argument on the selected row:
LAG/LEAD move by a constant offset with an optional default, FIRST_VALUE takes
the partition start, LAST_VALUE the current peer-group end, and NTH_VALUE the
absolute nth row once the current row has reached it.

A window expression is a dedicated AST node. The window path materialises the
filtered rows, partitions them, sorts each partition by the window ORDER BY and
computes values per row. Without ORDER BY an aggregate spans the whole
partition; with ORDER BY the default RANGE frame spans the peer group and all
earlier rows. The result then goes through projection, DISTINCT, the final
ORDER BY and LIMIT. Only a single base table and top-level window expressions
are supported.

A WITH clause is expanded before the select parser sees the statement. Each CTE
query is rewritten against earlier CTEs, then table references in the body are
replaced by a derived table with the CTE name as its alias. This keeps ordinary
SELECT, UNION, join and subquery paths unchanged. Recursive CTEs and column
lists are refused; every reference executes the CTE query rather than a shared
materialisation.

Date/time values are parsed to UTC time.Time values. Numeric inputs are Julian
days, with `unixepoch` selecting Unix seconds. Modifiers adjust the time in
place; formatting supports the common SQLite `strftime` conversions. The
implementation is deliberately UTC-only and does not yet model every modifier
or historical timezone rule.

JSON text is decoded with Go's JSON decoder using json.Number, then queried
through simple `$`, `.key` and `[index]` paths. Extracted objects and arrays are
returned as compact JSON text; scalar numbers and strings become SQL values.
The first JSON implementation covers validation, type inspection, quoting,
array/object construction and extraction only.

Common scalar functions are evaluated in the existing function dispatcher. The
text functions operate on runes; blob arguments use bytes where SQLite does.
`SELECT` without a FROM evaluates its expression list once, applies a constant
WHERE and returns zero or one row. This path does not support grouping or
aggregates.

`ORDER BY` records an explicit NULLS FIRST/LAST placement. Without it, ASC
places NULLs first and DESC places them last, matching SQLite. A shared
comparator is used by simple, joined, grouped and compound sorts. The index
planner only accepts an index whose implied null placement matches.

`PRAGMA foreign_key_check` scans each child table, resolves each REFERENCES
clause against the parent key and reports a row for a non-NULL child key with no
parent. The fkid follows the foreign_key_list order. WITHOUT ROWID children have
no exposed rowid. The check is independent of the foreign_keys enforcement flag.

`INSERT ... DEFAULT VALUES` builds a full row from the column defaults and runs
the normal insert path. `UPDATE ... SET column = DEFAULT` marks the assignment
as a default and evaluates it at the row, so a default expression can use the
old row values.

A column DEFAULT is evaluated for a column omitted by an INSERT. SQL VALUES
track which columns were present, so an explicit NULL stays NULL. The Go Insert
path fills trailing columns, INSERT SELECT fills unmapped target columns, and
WITHOUT ROWID tables use the same helper. Defaults are literal expressions; a
non-constant expression falls back to NULL.

Switching to WAL sets both header versions to 2 and commits page 1 through a
new WAL writer. Switching back checkpoints the WAL, rewrites page 1 with version
1 and commits it in rollback mode. The PRAGMA returns the resulting mode.

A PRIMARY KEY on a rowid table is a UNIQUE automatic index, not rowid storage.
The table parser records the key in UniqueSets before other UNIQUE constraints,
so automatic index numbers and reloads line up. A NULL key remains allowed, as
SQLite does on rowid tables. INTEGER PRIMARY KEY still becomes the rowid alias,
and WITHOUT ROWID keeps its separate primary-key b-tree.

RIGHT and FULL joins need the right side's unmatched rows, so the right relation
is materialised before the nested loop. Matching marks each right row; after the
loop, unmatched right rows are emitted with left-side NULLs. FULL also enables
the left-side unmatched path. The general join walk, WHERE, grouping,
projection and sorting then run unchanged. More than two relations with a
RIGHT/FULL join is refused rather than producing a wrong result.

`CREATE TABLE ... AS SELECT` runs the source first, builds a column definition
from the result names and the first row's storage classes, creates the table
through the normal path and inserts every row. An empty source still creates
the columns. IF NOT EXISTS returns before running the source query.

`INSERT ... SELECT` runs the source query first, materialises its rows, maps
each row through the target column list or positionally, and inserts it through
the normal row path. `INSERT OR IGNORE` skips a conflicting row. The source runs
inside the target transaction, so uncommitted rows are visible.

A top-level SELECT compound is split at UNION outside parentheses, quoted
strings and comments. Each arm runs through the normal select path, and a
left-to-right seen set applies UNION de-duplication while UNION ALL appends
everything. The first arm supplies the column names; a column-count mismatch is
an error. A WITH or INSERT statement is not treated as a compound.

LIKE and GLOB have their own predicate nodes. LIKE folds ASCII letters, GLOB
does not, and both support an ESCAPE character. GLOB also accepts `*`, `?` and
character classes. BETWEEN evaluates both bounds and uses the normal value
comparison; NULL in any operand yields NULL. All three participate in the
grouping, resolver and clone walkers.

CASE has its own expression node. A simple CASE compares its base value with
each WHEN value using SQLite equality; a searched CASE tests each WHEN for
truth. NULL never matches a searched WHEN, and a missing ELSE yields NULL. The
node is added to the aggregate, column-reference, resolver and clone walkers so
grouping, prepared statements and CASE inside CASE behave normally.

CREATE INDEX, TRIGGER and VIEW record IF NOT EXISTS on the parsed object. When
the name exists, the existing object is returned and the transaction writes
nothing, so no duplicate schema row appears. A plain duplicate CREATE still
fails.

`ALTER TABLE DROP COLUMN` removes the column from a table copy, rewrites every
row without that value and updates the CREATE TABLE text. A column tied to a
primary key, rowid alias, unique set, check, index, generated expression or
foreign key is refused. A generated column itself may be removed when nothing
else uses it.

`ALTER TABLE RENAME COLUMN` rewrites the CREATE TABLE text inside its
parenthesised body, the column list, primary key order, UNIQUE sets, CHECK
expressions, child foreign key columns and every index column/expression and
CREATE INDEX text. Table and index schema rows are updated in place. Dependent
views, triggers and parent-side foreign keys are refused.

`ALTER TABLE RENAME TO` rewrites the table schema row and CREATE text, updates
the table map and index table names, rebuilds automatic index names, and updates
the AUTOINCREMENT sequence row. Views, triggers and foreign keys that name the
old table are refused, so no stored SQL keeps a stale reference.

`ALTER TABLE ADD COLUMN` parses the definition through the normal column parser,
appends it to a copy of the table, rewrites every stored row with the default
value and then updates the CREATE TABLE text in the schema. The table copy keeps
the old schema available if any row fails. Only literal defaults are accepted;
NOT NULL without a default is refused when rows exist.

`DROP TABLE` frees the table's b-tree pages and overflow chains, every secondary
and automatic index b-tree, the schema rows, triggers and the AUTOINCREMENT
sequence row. `DROP INDEX` frees the index tree and its schema row. Both accept
IF EXISTS, and an automatic index name is refused.

`INSERT OR REPLACE` resolves a rowid conflict by deleting that row, then scans
every unique index for entries with the same key and deletes their rows before
the insert. A NULL key is not a conflict. A WITHOUT ROWID table replaces the row
with the same primary key. The insert then runs through the normal preflight and
constraint path.

`INSERT OR IGNORE` preflights rowid and unique-index conflicts before writing
the table row, so a skipped row leaves no partial change. Other constraint
failures happen before the table write as well. A failed row in a multi-row
VALUES list is skipped and the next row continues. UPDATE keeps its deferred
index rebuild, so it bypasses the preflight while old index entries remain in
place.

Foreign keys are checked only when `PRAGMA foreign_keys` is on. A child row
with any NULL key column is skipped. The parent key is a rowid alias, an
explicit REFERENCES column list, or the parent primary key. A parent delete or
key update scans the child tables and returns a constraint error while any row
still references the old key. Self-referencing rows are excluded from their own
parent check. CASCADE, SET NULL and SET DEFAULT are recognized but refused when
they would actually fire.

A UNIQUE constraint creates an automatic index named
`sqlite_autoindex_<table>_<n>` with no SQL text. The table parser records each
constraint in declaration order; the index loader and the table creator both
use that list, so existing SQLite automatic indexes become maintainable. An
automatic index is unique and BINARY/ASC. A key containing NULL is skipped by
the uniqueness check, so multiple NULLs are allowed.

A NOT NULL column rejects a missing or NULL value on every write path. A CHECK
expression is parsed and resolved against the table, then evaluated with the
row values; a NULL result passes because a CHECK fails only when it is false.
Column checks and table checks are kept in the same list in declaration order.

A STRICT WITHOUT ROWID table combines the column type checks with the primary
key b-tree storage. INSERT and UPDATE validate the row before building or
replacing the key, and the primary key keeps its NOT NULL rule. AUTOINCREMENT
has no rowid to allocate here, so it is refused.

A WITHOUT ROWID table stores its rows in an index b-tree rooted at the table's
root page. The row record keeps the primary key columns first in key order,
then the non-key columns in declaration order; the scan maps that back to
declaration order. INSERT builds the key, checks uniqueness through the key
prefix and inserts the full record. UPDATE and DELETE scan the index b-tree in
order and use the key. An index b-tree keeps real entries in interior pages, so
the write scan emits an interior cell after its left child. Deleting a key in an
interior cell can require a separator replacement; when that is not available,
the table records the deleted key and rebuilds its key b-tree at commit while
skipping those keys. Secondary indexes and triggers on a WITHOUT ROWID table
remain blocked.

A STRICT table validates every non-NULL value against its declared type on
INSERT and UPDATE, and enforces NOT NULL. INT/INTEGER require an integer,
REAL accepts an integer or a real, TEXT requires text, BLOB requires a blob and
ANY accepts every class. A rowid alias column is skipped because its value is
stored as the rowid. Existing SQLite STRICT tables take the same path, so their
indexes and triggers keep working.

Before a rollback-journal commit writes pages, `trimFreeTail` walks the freelist
and drops every free page at the end of the file. The remaining freelist is
rebuilt from scratch without those pages, the page count drops, and the file is
truncated after the dirty pages that remain are written. Only a contiguous free
tail can be removed, so an interior hole survives until `VACUUM`. WAL mode
skips this step because its page count is published by the log and the main file
is not rewritten per commit.

An emptied leaf is reclaimed together with its parent separator. The separator
key must survive because an index interior cell holds a live entry, not a copy
of the child's first key. Deletion therefore moves the separator into the
leftmost leaf of the right sibling (or the rightmost leaf of the left sibling at
the right edge), then removes the parent cell and returns the empty page to the
freelist. If the target leaf would overflow, the move is skipped and the empty
leaf stays reachable, which is safe but wastes one page. A parent with a single
cell keeps it, avoiding an interior page that has no separator.

A key that lives in an interior page, where SQLite keeps a real index entry
rather than a copy, is replaced by the largest leaf entry in its left subtree.
The predecessor cell moves up, keeping its payload and overflow chain, and the
old interior key's overflow chain is freed. The search for the predecessor
skips empty leaves, so an earlier delete cannot hide the true maximum. If no
predecessor exists, or the moved cell does not fit the interior page, that one
index is rebuilt at commit.

An UPDATE compares the old and new key of each index on the table. A key change,
including entering or leaving a partial predicate, records that one index for a
rebuild at commit; an unchanged key leaves the existing entry in place. The
insert path skips index insertion while an UPDATE is replacing the row, so the
unchanged entry is not inserted twice. DELETE records every index on the table
for a rebuild. That keeps commit work proportional to the changed indexes on an
UPDATE, though a DELETE still rebuilds all of them.

The planner treats an expression index like a column index. `indexTermPosition`
resolves a WHERE expression to an index position by column number for a plain
column and by structural expression equality for an expression. A partial index
is considered only when its predicate is implied: an exact WHERE term, a
disjunction-free `IS NOT NULL`, or a tighter comparison on the same expression.
`ORDER BY` matches an expression index with the same structural comparison.
The index cursor still seeks by encoded index values, so a prefix value from the
WHERE expression works unchanged.

`PRAGMA` statements are parsed before the SELECT and DML paths. Reads build a
materialised `Rows`; writes update a header field inside a write transaction or
a connection setting in memory. `user_version` and `application_id` touch page
1 and commit, so a header change follows the journal and WAL rules like any
other write. `table_info`, `index_list`, `index_info` and `table_list` describe
the parsed schema, including expression and partial indexes. `integrity_check`
scans every table row and reports the first read error instead of claiming a
page-level verification it does not perform yet.

An update is a delete followed by an insert in the same transaction. That keeps
cell construction and rowid alias handling in one path. A changed rowid is
checked for a collision before the old row is removed.

## Prepared statements

`DB.Prepare` and `Tx.Prepare` return a `Stmt` holding the SQL text and the
database or transaction handle. `Stmt.Query` and `Stmt.Exec` route to the
underlying handle. Prepare validates syntax immediately: placeholders are
masked with `0`, nested subquery text is validated recursively and replaced by
a fake scalar result, then SELECT, UPDATE, DELETE, INSERT or CREATE syntax is
parsed. Table and column resolution still happens on first execution.

The validator catches malformed outer and inner statements without touching the
database.

`DB.Query` keeps a cache of parsed SELECT trees keyed by the bound SQL text.
The cache holds 128 entries and is cleared when full. A cache hit returns a
deep clone of the tree, because resolving a query updates column positions and
can expand `SELECT *`. The cache is protected by its own mutex. Correlated
subquery placeholders are part of the cached tree and are cloned with it.

## Cross-process locking

A write transaction takes a whole-file advisory write lock with `F_SETLK` on
Unix and z/OS. The lock range starts at byte 0 and has length 0, which means to
end of file. It overlaps SQLite's PENDING, RESERVED and SHARED lock bytes, so a
C SQLite writer or reader cannot hold the file at the same time.

A public read operation takes a whole-file read lock for its duration. The
public API takes the lock once, then calls internal methods that do not lock
again. Cursors do not take their own lock. The same process keeps a read-lock
reference count per path, because `fcntl` locks belong to the process: the last
reader releases the kernel lock, not the first one.

`fcntl` locks belong to a process, so a package level map keyed by absolute path
holds a read/write mutex and a reference count. A writer uses `TryLock`; a
reader uses `TryRLock`. A conflict returns `ErrLocked` instead of blocking.

`Begin` acquires the path lock, then the file lock, before creating the WAL
writer. `Commit`, `Rollback`, a failed begin and `Checkpoint` release both.
`Close` returns `ErrBusy` with an open transaction and keeps the path reference
until the transaction ends.

On Windows `lockFile` is a no-op, so only the in-process path lock applies.

## Write-ahead log writes

A WAL commit never writes the main database file. The transaction assembles
dirty pages in memory, then appends one WAL frame per dirty page. Page 1 is
written last and carries the database size after the commit, which is the
commit record. The frame checksum chains from the previous frame, so a torn
tail is ignored on recovery.

An existing SQLite WAL is extended at its last valid frame. The reader keeps
the last checksum, salt, page size and valid end. A torn tail is truncated
before the append. A new WAL uses big-endian checksums and a random salt, a
form SQLite accepts on every host.

`DB.Checkpoint` copies each committed page from the WAL into the main file,
truncates the main file to the committed page count, syncs it, truncates the log
to zero bytes and clears the page cache. The log file stays, and the header keeps
version 2, so the database remains in write-ahead log mode with nothing left to
replay. `SetWALAutoCheckpoint` defaults to
1000 frames. A commit checks the frame count after it publishes the WAL and
runs the checkpoint while it still holds the database and file locks.

`Create` with `Options{WAL:true}` writes header versions 2 and creates the WAL
on the first write. A database SQLite created in WAL mode opens and writes the
same way.

## Secondary indexes

A supported index is an ascending or descending index over ordinary columns or
expressions on a rowid table, with BINARY or NOCASE collation per column. It may
be UNIQUE or partial. The planner uses only indexes whose key items are plain
columns and which have no partial predicate. Expression and partial indexes are
maintained for SQLite compatibility. The index key is a record of the indexed column values
followed by the rowid, which is SQLite's secondary index layout. Index payloads
use SQLite's index local-payload formula and an overflow chain when the key does
not fit the page.

The index b-tree is a B-tree, not a B+tree: interior cells hold real index
entries. A leaf split promotes one cell and removes it from the leaves. A parent
insertion produces the child sequence A, promoted, B by reusing the promoted
cell's raw bytes, so a large key and its overflow chain are not duplicated.
Interior splits promote a real cell and move its left child to the left page's
rightmost child.

Comparison follows each index column's direction and collation. A descending
column reverses the comparison for that position. A NOCASE column folds ASCII
letters for ordering and uniqueness. Range scans are not used on a descending
or NOCASE column, but equality prefixes and descending ORDER BY are. A NOCASE
index cannot serve a BINARY ORDER BY.

An index key item is an expression evaluated against the row, followed by the
rowid. A partial index evaluates its WHERE predicate and stores no entry when
the predicate is false. A partial unique index therefore only checks rows that
match the predicate. The supported scalar functions in index expressions are
`lower`, `upper`, `length` and `abs`.

A unique index checks the leading key columns against the existing tree before
inserting. The same check runs while building the index from table rows, so
creating a unique index over duplicate data fails and rolls back. The rowid
suffix keeps entries distinct in the b-tree.

Inserts maintain every supported index immediately. A delete or update marks the
table dirty and rebuilds its indexes at commit. The rebuild frees the old index
tree and its overflow chains, resets the root to an empty leaf, then scans the
table and inserts every new key. That keeps the update and delete paths correct
while the common insert path stays incremental. A future change replaces the
rebuild with index deletion and rebalancing.

A table with an unsupported trigger still blocks writes. The schema reader marks such an
index unsupported.

## Joins

The FROM clause is a list of tables with optional aliases and `ON` expressions.
Comma joins are cross products with no ON. `JOIN` and `INNER JOIN` take an ON
expression. `LEFT JOIN` applies NULL extension for a table row set that has no
match at that level. `CROSS JOIN` is accepted as a cross product.

Columns are flattened in FROM order. A qualified name `alias.column` resolves
through the alias, or the table name when no alias exists. An unqualified name
must match exactly one table; otherwise it is ambiguous. A rowid reference is
allowed only for a single-table query.

Execution is a recursive nested loop. Rows are appended to a flattened slice as
each table is scanned. The ON expression for the current level is checked before
descending. LEFT JOIN appends a row of NULLs when no candidate matched at that
level. WHERE is checked on the complete row. Projection, DISTINCT, ORDER BY,
LIMIT and OFFSET then run over the joined rows.

A join level can use an index nested loop. `findJoinProbe` looks for an `ON`
equality where one side is a column of the current table and the other side
belongs to an earlier table, and a supported index starts with the current
column. For each outer row the executor seeks the index to the outer value,
reads matching entries until the leading value changes, fetches each table row
by rowid, and checks the ON clause again. A LEFT JOIN with no match still emits
the NULL row. A join without such an index still full scans the inner table.

A joined row list feeds the same group evaluator as a single table, so
aggregates, GROUP BY, HAVING and aggregate ORDER BY work over inner and left
joins. The evaluator sees a flat row whose column positions follow FROM order.

## Views

`CREATE VIEW` stores a schema row of type view, a root page of 0 and the SELECT
text. The optional column list renames the result columns. A view in `FROM` is
parsed by the normal query path and materialised as a row list, so it can be
joined and used inside derived tables.

An `INSTEAD OF INSERT/UPDATE/DELETE` trigger on a view receives the NEW and OLD
rows and runs its body instead of storing the row. `INSERT INTO view` builds a
full NEW row and fires the trigger. `UPDATE view` and `DELETE view` materialise
the view rows, apply the WHERE clause, build OLD/NEW rows and fire the trigger
for each match. The view must have a trigger; view DML without one is refused.
The materialised view is read from the committed database state, not from the
open transaction, so a trigger that changes the base table before a later view
DML statement sees the older view. Existing SQLite views with INSTEAD OF
triggers work the same way.

`DROP VIEW` removes the schema row, the view entry and every trigger whose table
is that view.

## Subqueries

The  subquery support is a preprocessor, not a change to the expression
AST. Before the outer statement is parsed, `expandSubqueries` scans for
parenthesised `SELECT` text outside strings and comments. It runs the inner
query, then substitutes:

- a scalar value for a bare scalar subquery;
- a parenthesised value list after `IN`;
- `1` or `0` for `EXISTS`.

The inner query goes through the normal query path, so nested subqueries work.
`IN` and `NOT IN` value lists are a normal expression node with SQL three-valued
logic for NULL. `NOT` is a general unary expression.

The preprocessor does not expand a subquery directly after `FROM` or `JOIN`.
A derived table is parsed as a `fromItem` with its inner SELECT text, executed
once with `db.query`, and stored as a materialised list of rows and column
names. The join walker can then treat it like a table. Qualified references,
`SELECT *`, joins and aggregation all use the same flattened row layout.
Derived tables are not pushed into the outer planner.

A correlated subquery that fails without an outer row is replaced by a
placeholder column such as `__corr_0__` and recorded with its inner SQL. The
placeholder is added to the last FROM relation as an extra column. Each outer
row evaluates the inner SQL after replacing qualified outer references
(`alias.column` or `table.column`) with literals, executes it, and appends the
scalar or EXISTS result to the row. The outer expression then reads the
placeholder like a normal column.

A grouped query computes each correlated subquery once per group from the
group's first row and appends the results to every row of that group before the
aggregate arguments are evaluated. The projection and HAVING clause then read
the same placeholder values. This matches correlated references to grouping
columns; a reference to a non-grouped column uses the first row, as SQLite
allows but leaves unspecified.

A correlated `IN (SELECT ...)` becomes `IN (__corrin_N__)`. The placeholder
value is a record of the inner result values, encoded as a blob. The `IN`
expression decodes that blob and applies SQL NULL semantics. Correlated DML
uses the same placeholder mechanism: `UPDATE` and `DELETE` can expand correlated
subqueries before parsing, evaluate them per scanned row against the current
transaction, and then test the WHERE clause. The interior query uses the
transaction's uncommitted state.

Only qualified outer references are substituted. Correlated subqueries with
grouping are refused.

DML statements are expanded before parsing too, so `UPDATE ... WHERE id IN
(SELECT ...)` and `DELETE ... WHERE EXISTS (SELECT ...)` work.

## Aggregation

A SELECT with an aggregate or GROUP BY takes the group path. It reads the
matching rows, evaluates each GROUP BY expression per row, and uses an encoded
group key. Numeric keys normalize integers and reals to one representation, so
1 and 1.0 group together. Text and blob keys are length prefixed.

Each group keeps one accumulator per aggregate and a copy of its first row for
bare-column expressions. Input rows are not retained. `count`, `sum`, `avg`,
`min`, `max`, `total`, HAVING and aggregate ORDER BY read the accumulator state
after the scan. A join feeds the same builder row by row.

When the number of in-memory groups reaches `DB.groupSpillGroups` (default
100000), each group's key, first row and accumulator state is written to one of
64 partitioned temporary files. The group key hashes to the same partition in
every spill batch, so a later merge sees all state for that key. The merge
rebuilds one accumulator per key and combines counts, sums, all-integer flags
and min/max candidates. The temporary files are removed after the merge.

Expressions that contain aggregates are evaluated by a group-aware walker.
Literals, arithmetic, comparisons and boolean operators are handled recursively.
A bare column takes the first row of the group, which matches the common
SQLite behavior for an aggregate query without a grouped column.

Without GROUP BY an aggregate query still produces one row, even when the table
is empty. `count` is 0, `sum`, `avg`, `min` and `max` are NULL, and `total` is
0.0.

DISTINCT runs after projection and before LIMIT and OFFSET. The normal
non-group SELECT path uses the same ordering.

## Query planning

The planner looks at top-level `AND` terms and builds an equality prefix over
consecutive leading index columns. The next index column can carry an inclusive
or exclusive range. A longer equality prefix scores higher, so `(a,b)` wins
over `(a)` when both `a` and `b` are constrained. An ascending `ORDER BY` can
start at the equality prefix or at the beginning of the index.

`IndexCursor.SeekPrefix` descends to the first entry whose leading values are
greater than or equal to the bound. An interior frame marks its own key as the
next entry after the left child, so the traversal does not repeat the key or
descend the same child twice. The scan stops at the upper bound.

Each index entry ends with the rowid. The planner fetches the table row by rowid
with a direct b-tree descent, fills the rowid alias, then applies the full WHERE
clause again. That repeat is necessary because the index bound covers only the
first column. If the index supplied the order, the final sort is skipped.

The planner can also intersect two equality indexes. It collects rowid sets from
each index range, intersects them, fetches the table rows by rowid and rechecks
the full WHERE clause. A composite index that covers both equality columns is
preferred, so intersection is used only when the best plan has a one-column
equality prefix and no order service.

## How the algorithms differ from C SQLite

The file format is the same; almost nothing else is. The differences that decide
performance:

* **No bytecode virtual machine.** C compiles a statement to VDBE opcodes that the
  loop in `vdbe.c` executes; here a statement is a tree of Go expressions evaluated
  per row, with a Go method call and a type switch at every operator. That is the
  constant factor behind most of the remaining gap: an expression costs tens of
  nanoseconds instead of a few, and per-statement planning is repeated (C compiles
  once, though this engine now caches DML plans, the ANALYZE statistics and an
  immutable schema). A prepared SELECT also clones its parsed tree per execution,
  because evaluation writes the parameter bindings and the resolver's column indexes
  into the nodes and `eval` carries no context: the clone is what makes one prepared
  statement safe to run on several connections at once. Removing it would mean
  threading an evaluation context through every node type.
* **No statement journal.** A prepared `UPDATE` or `DELETE` here collects the
  matched rows first and then writes them, because the scan cursor walks pages the
  write mutates; C keeps a statement journal and updates in one pass. That is why
  `update` needs 9 allocations per statement and a `rows []rowMatch` buffer.
* **Page changes are re-serialised.** A page is parsed into cells, mutated, then laid
  out again (deferred to once per transaction, ). C edits the page image in
  its cache in place and writes it once.
* **Subqueries are expanded, not coroutines.** A non-correlated subquery is evaluated
  once and its literals spliced into the outer statement; a correlated one is
  substituted per row. C runs subqueries as coroutines on the same VDBE.
* **Our own planner, with statistics-based cost estimates.** Index choice uses
  `sqlite_stat1` rows and distinct counts, plus fixed preferences (longer equality
  prefix, covering scan, skip-scan, multi-index OR). Join order uses filtered row
  estimates, index fanout and rowid probes, with structural handling for rowid
  chains and stars. C has a cost model over page counts and, with stat4,
  histograms. The plans agree on the corpus and the audit, but non-chain join
  graphs still use simpler heuristics.
* **fts5 is the C layout, not the C algorithm.** The five shadow tables and the
  record format are byte compatible. Segments append per transaction and merge
  incrementally at the segment budget. Deletes and updates rewrite the affected
  postings, and the merge collapses delete markers and postings by document
  order. The implementation follows C's observable semantics rather than its
  internal merge code.
* **WAL coordination uses the SQLite `-shm` region.** Readers hold read marks in
  the shared region, writers take C's byte ranges, and checkpoints stop at the
  oldest active mark. A missing or stale region falls back to the whole-file lock
  and the `<db>-wal.idx` sidecar. `OpenReadOnly` never writes `-shm`.
* **No shared cache, no page-level MVCC.** A commit publishes page images into the
  read cache and readers hold generations; C forks a page's image while another
  connection reads it.

What is the same: the on-disk B-tree, record and overflow formats, the rollback
journal and WAL record formats, the fts5 shadow tables, the planner's *decisions* on
the workloads measured here, and the semantics of the SQL subset, which the corpus
and random sweeps compare statement by statement.

## Triggers

A supported trigger is a BEFORE or AFTER row trigger for INSERT, UPDATE or
DELETE on a rowid table. The body accepts INSERT, UPDATE, DELETE, SELECT and
RAISE statements. A SELECT body is executed and its result discarded.
`WHEN` and the body may use `OLD.column`, `NEW.column`, `OLD.rowid` and
`NEW.rowid`.

The parser stores the original CREATE TRIGGER text in sqlite_schema and splits
the body into statements. At fire time the executor substitutes OLD and NEW
references with SQL literals, so trigger bodies reuse the normal DML path. The
active trigger name is held in a set while its body runs; a recursive firing of
the same trigger is skipped, matching SQLite's default `recursive_triggers=0`
behavior. A depth cap catches mutual recursion through different triggers.

BEFORE triggers run before the table change. AFTER triggers run after it. An
UPDATE fires only UPDATE triggers, even when the rowid changes. The internal
delete and insert that implement the row replacement suppress the DELETE and
INSERT triggers. `UPDATE OF` compares the OLD and NEW values of the listed
columns.

`splitStatements` tracks BEGIN, CASE and END while inside a CREATE TRIGGER, so
the semicolons of a trigger body do not end the statement. This matters for
`Exec` with several CREATE TRIGGER statements in one string.

`RAISE(IGNORE)` returns a sentinel that skips a BEFORE insert, update or delete.
In an AFTER trigger it stops the trigger program without undoing the row.
`RAISE(ABORT)`, `RAISE(FAIL)` and `RAISE(ROLLBACK)` return a constraint error
with the message; the caller decides whether to roll back the transaction.

`DB.SetRecursiveTriggers(true)` lets the same trigger fire while it is already
active. The default keeps the active-trigger set, matching SQLite's
`recursive_triggers=0`. A depth cap still stops mutual recursion.

Unsupported trigger shapes are INSTEAD OF and triggers on views. A table with
an unsupported trigger is blocked for writes.

## database/sql

The package registers a driver named `sqlite` in `init`. The driver keeps one
engine per absolute path in a process registry, because `database/sql` may open
several connections for one handle and two engines on one file would not see
each other's writes. A per-engine read/write mutex serialises access: two read
statements take it shared, so a program with several connections gets parallel
reads, while a write or a transaction takes it exclusively. A transaction holds
it from `Begin` to `Commit` or `Rollback`, and the same connection routes its
statements through the open `Tx`, so a statement inside a transaction sees
uncommitted rows and no other connection reads those rows.

`driver.Conn` implements `ExecerContext`, `QueryerContext`, `Pinger`,
`ConnBeginTx` through `Begin`, `Prepare`, and `DriverContext` through
`OpenConnector`. `driver.Stmt` supports repeated execution. `driver.Rows`
materialises the current result, because the  scan API is materialised.
`:memory:` creates a private temporary file, removes it on open, and deletes it
when the last connection closes.

The concurrency choice is conservative. It favours correctness over parallel
reads.  can replace the single mutex with a read/write lock and a page
snapshot when the writer commits.

## SQL subset

`UPDATE` and `DELETE` support a rowid table, a comma separated assignment
list of literals or arithmetic expressions over columns, and the same `WHERE`
grammar as `SELECT`. Assigning the rowid alias or `rowid` moves the row, after a duplicate
check.

`SELECT` supports:

- `*`, plain columns, `rowid`/`oid`/`_rowid_`, and `count(*)`;
- column aliases with `AS`;
- `WHERE` comparisons, `AND`, `OR`, parentheses and `IS [NOT] NULL`;
- one or more `ORDER BY` terms with `ASC` or `DESC`;
- `LIMIT` and `OFFSET`;
- `?` placeholders, bound before parsing.

The expression evaluator uses SQLite's storage class order and BINARY text
comparison. It does not apply column affinity, so a comparison between a text
column and a numeric literal follows the literal's class. The engine adds
affinity, indexes and a cost-based planner.

A transaction query scans the uncommitted pages through the write transaction's
page map. A committed query scans the file through the shared page cache.

## z/OS

The package uses only portable file calls: `OpenFile`, `ReadAt`, `WriteAt`,
`Sync`, `Truncate` and `Remove`. There is no `mmap`, no `flock` and no cgo.
That choice keeps the z/OS build simple and avoids XPLINK and EBCDIC conversion
boundaries.

A database file is binary. On z/OS the file must be tagged binary, or left
untagged, so `_BPXK_AUTOCVT` never converts a page. SQLite text is UTF-8 and
stays UTF-8 in the file. The application decides how to present it.

The page cache budget is a constant, not a percentage of the address space,
because z/OS address spaces vary. A future change can expose the budget through
an option and validate large files on the platform.

## Verification

The tests use the SQLite 3.54.1 shell as an oracle:

- create a database and rows here, then run `PRAGMA integrity_check`, `SELECT`
  and `length`/`hex` in SQLite;
- create a database, index, view, trigger and 500 rows in SQLite, then scan it
  here;
- force a page 1 schema root split with 300 tables and check the file in
  SQLite;
- store a 320 KiB text value in a 512 byte page database and read it from both
  sides;
- write a rollback journal, corrupt the pages, and reopen;
- roll back a transaction and check the file;
- drive the same database through `database/sql`, including prepared
  statements and a transaction that reads its own uncommitted rows.

Benchmarks are in `bench_test.go`. `docs/BENCHMARKS.md` records the current
baseline, the C comparison and the measurement methodology.

## Accepted limits

The engine supports writes to tables with secondary indexes and triggers. The
remaining differences from C SQLite are tracked in `docs/GAPS.md`. The main
limits are the refused fts3/fts4 creation, PRAGMA settings that have no meaning
in a pure Go engine, planner choices for non-chain join graphs, and error
messages that do not always match C text or codes.


## date/time functions

Date/time arguments parse to UTC time.Time values. Numeric input is a Julian
day unless `unixepoch` is used. Modifiers adjust the value in place and
`strftime` supports the common conversions. The implementation is UTC-only and
does not reproduce every historical timezone rule.


## more numeric and string functions

The additional scalar functions reuse the existing value conversion helpers.
`printf`/`format` handle common width, precision and verb combinations rather
than the full SQLite formatter. Random blobs use crypto/rand bytes.


## CAST and blob literals

`CAST` parses a type name, reduces it to an affinity (integer, real, numeric,
text or blob) and converts the value with SQLite's prefix, truncation and
numeric rules. Blob literals decode at lex time. `REPLACE INTO` is rewritten
to `INSERT OR REPLACE` before the normal insert path.


## INTERSECT and EXCEPT

Compound SELECTs split at UNION, INTERSECT and EXCEPT and evaluate left to
right. INTERSECT and EXCEPT deduplicate both sides by encoded row; UNION keeps
its existing de-duplication while UNION ALL appends.


## NATURAL JOIN and JOIN USING

The parser records the join kind and the USING list. Once the relation columns
are known, the loader builds equality ON terms and marks the right-hand copies
of joined columns hidden for `*` and unqualified lookup. Qualified lookup sees
all columns.


## compound ORDER BY and LIMIT

A compound query strips a top-level trailing ORDER BY and LIMIT before the arms
run. The rows are combined first, then sorted against a synthetic result table
so ordinals, result names and aliases resolve, and finally limited. C SQLite
restricts compound ORDER BY terms to result columns or ordinals; expression
terms are rejected.


## group_concat and string_agg

The aggregate parser accepts an optional separator expression. The streaming
accumulator keeps the concatenated text, the separator of its first value and a
flag for NULL-only groups. The spill snapshot carries the text and the first
separator so merging partitioned groups preserves the separator. Window
aggregates rebuild the text over the frame.


## aggregate FILTER

The aggregate parser accepts FILTER (WHERE expr). The streaming accumulator
evaluates it before every step, so spill snapshots need no filter state. The
materialised and window aggregate paths evaluate the same predicate while
building their row list.


## aggregate ORDER BY

The aggregate parser accepts ORDER BY inside the argument parentheses. The
streaming group_concat accumulator stores each value with its evaluated sort
keys and separator and sorts at the end. Spill snapshots carry the items so
partition merging preserves the order. Other aggregates accept ORDER BY but
its result does not depend on it.


## DISTINCT aggregates

The aggregate parser accepts DISTINCT or ALL before the argument. The streaming
accumulator keeps a set of encoded argument values and skips repeats. The
materialised group path filters rows before its aggregate loop. Group spill is
disabled when any aggregate is DISTINCT, because merging per-partition seen
sets would otherwise double count a value that appears in two batches.


## IS DISTINCT FROM

The parser creates a normal binary comparison with the operators IS DISTINCT
FROM or IS NOT DISTINCT FROM. The evaluator handles NULL before the ordinary
comparison operators: two NULLs are not distinct, one NULL is distinct, and
non-NULL values use the normal value comparison. The SELECT-list FROM scanner
skips a FROM that follows IS [NOT] DISTINCT.


## COLLATE expressions

Expressions carry an optional collation through qcollate; resolved column
references also carry their declared collation. Binary comparisons, IS DISTINCT
FROM, ORDER BY, min/max and index prefix checks use the collation. Table
creation now accepts a column COLLATE clause, and automatic indexes inherit the
column collations.


## SQL transaction statements

DB keeps a sqlTx pointer for a transaction started by SQL BEGIN. Exec routes
later statements to that Tx, and Query routes reads to the same Tx so
uncommitted rows and schema changes are visible. COMMIT/END commits and
ROLLBACK discards; both clear the pointer. Savepoints are rejected.


## SQL savepoints

A savepoint copies the write transaction's page map, dirty/original/free flags,
header, sequence state, table/index/trigger maps and rowid caches. ROLLBACK TO
restores that snapshot and discards later savepoints; RELEASE discards the named
savepoint and everything after it. Parsed page caches are dropped so they are
rebuilt from the restored images.


## VACUUM and VACUUM INTO

VACUUM INTO dumps the source to SQL, drops the outer transaction statements,
creates the destination with the source page size and replays the script.
VACUUM writes that copy to a sibling temporary file, closes the source, removes
journal files, renames the copy and opens it again. The DB value adopts the new
file, cache and lock without copying the mutex.


## read-only ATTACH

A schema-qualified FROM name (for example aux.t) opens the attached DB value,
loads that table with a read lock and materialises its rows as a join relation.
The existing join, grouping and projection paths then work unchanged. Writes to
an attached database are refused because only the main file has a write path.


## EXPLAIN QUERY PLAN

ExplainQueryPlan parses the statement, loads and resolves its relations and
reuses chooseIndex and findJoinProbe to report the access path. It emits the
same four columns as SQLite but describes this engine's plan, not SQLite's
bytecode.


## attached DML

A qualified DML target is detected before dispatch, the schema prefix is
removed and the statement runs through the attached DB's own Exec, which opens
and commits a transaction on that file. Main-qualified targets use the main
connection. A write to an attached file inside an explicit main transaction is
refused rather than pretending to be atomic.


## attached DDL

A schema-qualified DDL target is detected for CREATE, DROP, ALTER, ANALYZE and
REINDEX, its prefix is removed and the statement runs through the attached
DB's own Exec. Attached views are read through the attached connection and
materialised as join relations. Cross-database transactions remain unsupported.


## JSON mutations

Documents remain Go interface trees. Paths parse into key/index steps; json_set
and json_insert add missing members, json_replace only changes existing ones,
json_remove deletes members, and json_patch applies RFC 7396 recursively. The
result is re-encoded with JSON text.


## JSON group aggregates

The aggregate parser accepts a second argument for json_group_object. The
streaming accumulator stores SQL Values for array items or object key/value
pairs; spill snapshots carry both lists and merge by append. Object output
keeps input order and duplicate keys.


## JSON table-valued functions

FROM name(args) parses argument expressions into a table-function from item.
json_each walks the selected node's immediate children; json_tree walks the
whole subtree. Rows are ordinary join relations. IDs are sequential, not the
JSON byte offsets C SQLite reports.


## JSON formatting and validation

json_pretty re-encodes a decoded document with a configurable indent.
json_error_position reports the Go decoder's one-based byte offset for a
syntax error. json_valid with flags accepts the text bit and treats the JSON5
bit as strict JSON, because the JSON5 translator is not implemented.


## COLLATE in grouping and predicates

Group key values are folded through the group expression's collation before
hashing, so streaming groups, spill partitions and merged groups agree. DISTINCT
uses the projected item collations. IN and BETWEEN compare under the left
operand's collation. ORDER BY integer ordinals are replaced with the matching
select item expression at parse time.


## JSONB encoding

The encoder writes each element as a JSONB header (shortest form) plus its
payload. Numbers keep their text spelling, strings use the plain text type,
and arrays/objects concatenate child elements. The decoder validates header
sizes, element types and exact blob length, then rebuilds the JSON tree used
by the other JSON functions.


## JSONB functions

The jsonb_* functions build a JSON tree, apply the same mutation or extraction
logic as their text counterparts and encode the result back to JSONB. Group
aggregates reuse the JSON group value lists and encode the final array or
object as JSONB.


## JSON5 input

A recursive JSON5 parser translates input to strict JSON before the existing
decoder runs. It handles comments, unquoted keys, single quotes, JSON5 escapes,
trailing commas and extended number forms. Decoding keeps the strict path first,
so canonical documents are unaffected.


## PRAGMA introspection and query_only

function_list, module_list, compile_options, pragma_list and collation_list
return static introspection rows describing this engine. query_only is checked
before dispatch in DB.Exec and Tx.execOne, allowing reads, PRAGMAs and
transaction control while refusing writes and DDL.


## compatibility PRAGMAs

A default table holds the integer compatibility settings; a per-connection map
stores overrides. Reading and writing these names no longer fails, but most are
accepted as compatibility no-ops until their behavior is wired into the engine.


## count_changes

When count_changes is on, a DML statement sent through Query is executed and
its Result.RowsAffected becomes a single row in a one-column result. RETURNING
is checked first, so a returning statement still yields its returning rows.


## ignore_check_constraints

Tx carries an ignoreChecks flag copied from the connection setting at Begin and
updated when the pragma is set inside a transaction. The shared constraints
function still enforces NOT NULL, then returns early before evaluating CHECK
expressions when the flag is set.


## reverse_unordered_selects

After DB.query returns a SELECT/WITH result, the top-level rows are reversed when
the setting is on and the statement has no top-level ORDER BY. Statements with
LIMIT/OFFSET are skipped because the rows have already been limited.


## case_sensitive_like

Each parsed SELECT is walked before execution and its LIKE nodes receive the
connection's case_sensitive_like flag. LIKE matching then chooses folded or
exact rune comparison; GLOB always uses exact comparison.


## defer_foreign_keys

Tx carries deferAllFK, copied from the connection setting and updated when the
pragma changes inside a transaction. Child checks and NO ACTION parent checks
skip when either the constraint is declared deferred or the pragma is on. The
commit-time deferred scan checks every table. Commit and rollback clear the
connection setting.


## column name pragmas

Resolved column references carry their owning table, and a parsed SELECT carries
the full/short column-name flags. Result builders use one helper that gives an
explicit alias priority, then the table-qualified name for full mode or an
explicitly qualified reference with short mode off, and otherwise the bare
column name.


## WITH before DML

DB and Tx exec paths expand a leading WITH before dispatch. Tx.Query detects
complex FROM clauses (multiple relations, derived tables, table-valued
functions or views), materialises each relation from the transaction's own rows,
and runs the existing join/group projection over those relations.


## IS TRUE and IS FALSE

The IS branch accepts TRUE and FALSE after an optional NOT. A qisbool node
returns true only when the operand is non-NULL and its truth value matches; the
NOT forms wrap it in qnot, so NULL becomes true for IS NOT TRUE/FALSE.


## CTE materialization hints

parseWith records MATERIALIZED and NOT MATERIALIZED. A MATERIALIZED CTE without
a column list runs once, reads its result column names and replaces itself with
a literal-derived table. NOT MATERIALIZED stays a derived query; a column list
still forces materialisation.


## EXPLAIN

EXPLAIN reuses the query-plan describer and renders a small instruction stream
with SQLite's eight columns. Opcodes name this engine's operations; they are not
the C library's VDBE bytecode. Non-SELECT statements produce Init/Halt only.


## ATTACH inside a transaction

ATTACH/DETACH no longer reject an open main transaction. Tx.Query detects a
schema-qualified FROM item, opens the attached table or view read-only, and
materialises its rows for the normal join/group projection. Attached writes
still fail because there is no cross-database commit protocol.


## RENAME COLUMN dependencies

After the table, indexes and foreign keys are updated, each dependent view and
trigger has its stored SQL rewritten with the shared identifier rewriter. Views
also update their select text; triggers update their WHEN, body statements and
UPDATE OF columns, then save the new schema row.


## RENAME TO dependencies

After the table and its indexes are renamed, dependent views and triggers have
stored SQL rewritten. Child foreign keys change their parent table name and the
child CREATE TABLE REFERENCES clause is rewritten. DROP COLUMN dependency
rewriting remains separate.


## DROP COLUMN dependency safety

The drop path now checks dependent views and triggers before rewriting rows. A
column-level CHECK that belongs to the dropped column is removed from the
constraint list; table-level checks that mention the column still refuse.


## temp storage and memory pragmas

groupBuilder keeps its DB pointer so spill files use temp_store_directory.
default_cache_size mirrors the cache size setting. shrink_memory clears the page
cache and parsed SELECT cache from both Exec and Query paths.


## generate_series

The table-function loader evaluates constant start/stop/step arguments, converts
them to integers like the C extension and materialises value rows. A one-million
row cap protects the materialising executor; hidden start/stop/step columns are
not exposed yet.


## UPSERT with INSERT SELECT

execInsertSelect now carries the parsed upsert spec. A constraint failure from
the per-row insert invokes applyUpsert with that row's values; DO NOTHING skips
the row and DO UPDATE applies the excluded substitution.


## RETURNING through Exec

DB.Exec and Tx.Exec detect a RETURNING clause on a DML statement and dispatch
the statement without the clause. The statements run normally and their rows
are discarded, matching sqlite3_exec; Query keeps the returning-row path.


## VALUES

A small VALUES evaluator expands each parenthesized literal row, checks consistent
column counts and names the columns column1..columnN. Derived-table parsing now
accepts VALUES, and compound splitting accepts a VALUES first arm so recursive
CTEs can use a VALUES seed.


## implicit FROM aliases

The FROM parser accepts a bare identifier after a table or derived table when it
is not a clause keyword, stores it as the relation alias, and leaves AS-based
aliases unchanged.


## aliases in ORDER BY and GROUP BY

At the end of parseSelect, ordinal terms are already mapped to item
expressions. Bare qcol terms that match an explicit result label are replaced by
the same item expression, so later resolution and evaluation see the underlying
source expression.


## database_list attachment order

Attach records the alias in attachedOrder and Detach removes it. database_list
emits main first, then each live attachment with its sequence, alias and path.


## ADD COLUMN constraints

ADD COLUMN now carries CHECK expressions into the table constraint list and
REFERENCES clauses into the foreign key list. The row rewrite temporarily
ignores CHECK evaluation so existing rows are not revalidated, as in SQLite;
later writes enforce the new constraint. COLLATE is stored on the column.


## WITH before DML RETURNING

DB.Query detects a WITH whose body starts with INSERT, UPDATE or DELETE, expands
the CTEs first and delegates the resulting DML to Query so the RETURNING path
runs. SELECT WITH handling is unchanged.


## scalar min and max

The aggregate parser turns min/max followed by a comma into a scalar funcExpr
with the full argument list. The scalar evaluator returns NULL if any argument
is NULL and otherwise applies SQLite's tie rules for min and max.


## INDEXED BY and NOT INDEXED

A FROM item records an index hint after its alias. chooseIndex validates the
name, restricts candidates to that index, and falls back to a full scan of the
hinted index when no constraint uses it. NOT INDEXED returns no index plan.
Inner join relations do not yet consult hints.


## table-valued pragmas

A FROM name beginning with pragma_ becomes a table function. Its first constant
argument builds a PRAGMA statement, the existing pragmaRows result supplies the
columns and rows, and the relation joins like any other table function. A bare
pragma_ name with no parentheses is treated as a zero-argument function.


## misc scalar functions

The scalar dispatcher adds optimizer hints, LIKE/GLOB function forms, SQLite
version/source strings, compile-option queries and soundex. LIKE uses the
default case-insensitive folding for this function form.


## INSERT OR FAIL and OR ROLLBACK

The insert parser accepts FAIL and ROLLBACK. In autocommit, FAIL commits the
partial statement transaction before returning the constraint error; ROLLBACK
rolls it back. In a transaction, FAIL leaves earlier rows in place and
ROLLBACK calls Tx.Rollback, which clears the connection transaction pointer.


## UPDATE OR FAIL and ROLLBACK

runUpdate preserves its partial RowsAffected when a row fails. In autocommit,
FAIL commits the statement transaction and ROLLBACK discards it. In a
transaction, FAIL leaves earlier updates, while ROLLBACK calls Tx.Rollback.


## ROWS window frames

The OVER parser records ROWS frame bounds and offsets. For each partition row,
windowFrameRange clamps the start and end to the partition. Aggregate windows
evaluate the frame slice; value functions index the frame; an empty frame yields
NULL or a zero count. RANGE and GROUPS are rejected for now.


## RANGE peer frames

RANGE frames without offsets map CURRENT ROW to the current peer group and
unbounded bounds to the partition ends. The existing value-function and aggregate
paths use the same frame positions. RANGE offset frames were not implemented.


## RANGE offset frames

For a numeric single ORDER BY key, RANGE bounds add or subtract the integer
offset from the current key (direction reversed for DESC) and find the first or
last partition row inside the threshold. NULL and non-numeric keys fall back to
the current peer group.


## GROUPS frames

GROUPS frames count peer groups from the partition's ORDER BY keys. The window
code builds group start/end arrays, maps the current row to its group and applies
group-count offsets before slicing the frame for aggregates and value functions.


## window EXCLUDE

The OVER parser records an exclusion mode after the frame. windowFrameIndexes
builds the frame slice, then removes the current row, the whole peer group or
the peer group except the current row. The filtered list feeds aggregates and
value functions.


## named windows

parseSelect records WINDOW definitions as windowSpec values. OVER name stores a
specName on the windowExpr, and after parsing each window reference is replaced
by the named spec. Optional inline overrides on a named window are not supported.


## named window overrides

overBody accepts an initial window name, then parses inline order/frame clauses.
Resolution starts from the named spec and replaces only fields supplied inline;
an inline partition is rejected. Missing fields inherit from the base window.


## CREATE VIRTUAL TABLE

Virtual definitions store the CREATE VIRTUAL TABLE text with root page 0. The
schema loader parses the module and arguments. A query over a virtual table
dispatches to the same generate_series/json_each/json_tree relation builders used
by table functions. DROP skips tree freeing when the root is 0.


## CREATE TEMP TABLE

A lazily created private database file backs temporary tables. CREATE TEMP
TABLE strips the TEMP keyword and runs the CREATE TABLE in that database.
Unqualified FROM and DML targets check the temporary database first, so temp
names shadow main names. Closing the connection closes and removes the file.


## temporary objects

CREATE TEMP VIEW/TRIGGER strips TEMP and executes in the temp database. CREATE
INDEX and ALTER TABLE detect a temp target through their ON/table name. Temp
views are materialised by querying the temp connection. database_list inserts a
temp row before attached databases.


## temp DROP objects

tempTarget now recognises DROP TABLE/VIEW/INDEX/TRIGGER and checks the matching
temp catalog before routing the statement to the temp database. Temp drops run
through the normal drop paths in that database.


## schema master relations

A FROM name matching sqlite_master/sqlite_schema reads the main catalog entries.
sqlite_temp_master/sqlite_temp_schema read the private temp catalog. Both
relations expose type, name, tbl_name, rootpage and sql; a missing SQL becomes
NULL.


## temp pragma metadata

table_info checks the temp catalog before main and resolves temp views too.
index_list selects the temp catalog when the table lives there. index_info
remembers whether the index was found in temp and resolves its columns against
the temp table.


## attached write transactions

DB keeps one open Tx per attached database while the main SQL transaction runs.
Attached writes and DDL use that Tx, reads materialise its uncommitted rows, and
COMMIT/ROLLBACK drive the attached transactions. DETACH waits until none are
pending. Commit failures after attached commits are not rolled back across files.


## attached savepoints

The main transaction's savepoint list is mirrored into every attached
transaction. New attached transactions inherit the active names at creation.
SAVEPOINT, RELEASE and ROLLBACK TO drive both sides, so attached writes follow
the main savepoint nesting.


## connection counters

Each DB tracks changes, totalChanges and lastRowid. Exec records a result after
every DML statement and accumulates totalChanges. Parsed queries receive the DB
pointer so changes()/total_changes()/last_insert_rowid() can read the counters
during expression evaluation.


## attached 2PC recovery

Before committing attached transactions, DB writes an intent file containing
the main FileChangeCounter and a list of attached file backups. Main commit
advances the counter and then removes the intent. Opening main compares the
counter with the intent: unchanged restores the attached backups, advanced keeps
the attached commits.


## windows over joins

When a window query has joined relations and no grouping or outer join,
queryWindowJoin materialises the nested-loop rows, applies ON and WHERE, and
runs the existing window projection over the flat joined rows.


## windows over left joins

queryWindowJoin records whether each relation matched. For a LEFT JOIN level
with no match, it appends NULLs for that relation and continues, so the window
projector sees the same rows a normal left join would produce.


## grouped windows

queryWindowGrouped builds group accumulators, applies HAVING, then creates one
synthetic row per group from its representative row plus aggregate values.
Window arguments and ordering that mention aggregates are rewritten to synthetic
column slots before evalWindow runs.


## right/full window joins

For two-relation RIGHT/FULL joins, queryWindowOuter2 materialises both sides,
emits matches, then unmatched right rows (RIGHT/FULL) and unmatched left rows
(FULL) with NULL padding before window projection. Qualified ORDER BY terms
evaluate their source column instead of a same-named projected column.


## frame offset expressions

windowBound parses a full expression and evaluates it while parsing. The offset
must be a non-negative integer. ROWS, RANGE and GROUPS then keep using the
integer offset, so the frame machinery is unchanged.


## math functions

math.go evaluates the optional SQLite math functions. mathArg converts an
integer, real or numeric text prefix; a NULL, a non-numeric text or a blob
yields NULL. Domain errors return NULL and non-finite results are kept, matching
SQLite's result_double behaviour.


## decimal and uint collations

decimalCompareText compares text as exact big.Rat values and uintCompare walks
digit runs with leading zeros ignored. Both are accepted by index metadata and
by comparisons, grouping and deduplication. Scalar decimal functions share
parseDecText, which preserves scale for text input, and decimal() renders a real
through its exact binary expansion.


## decimal_sum

decimal_sum accumulates exact big.Rat values and tracks the widest input
scale, so the result keeps the same trailing zeros as the SQLite decimal
extension. It is wired through streaming groups, materialised grouping and
window evaluation.


## legacy_alter_table

When the pragma is on, ALTER TABLE RENAME TO updates the table, its indexes and
triggers whose ON table is the renamed table, but leaves views, trigger bodies
and child foreign keys untouched. The default path keeps rewriting all
dependents.


## sqlite_stat1 in index choice

chooseIndex loads the sqlite_stat1 rows, keyed by index name. The estimate for
an equality prefix is the average rows per distinct prefix, the value ANALYZE
already writes. Range plans divide the table row count by the range column
average. Statistics only choose among plans that already satisfy the WHERE
clause; an absent or stale stat row leaves the previous heuristic in place.


## comma-join ordering

reorderCommaJoin reads table row counts from sqlite_stat1 (the first number of
any stat row for the table), sorts a comma join by increasing row count, and
rewrites the join table offsets. Column references are reset and resolved again
against the new offsets. The rewrite runs after resolveJoin and before
queryJoin in Query, Tx.Query and EXPLAIN QUERY PLAN.


## covering indexes

indexCoversQuery builds a covered-column bitmap from the index key columns and
walks select items, WHERE and ORDER BY for column references. A plan marked
cover rebuilds the table row from the index entry with NULLs for unindexed
columns, so queryWithIndex skips getRow. Indexes with expression keys are not
covering.


## automatic join indexes

When findJoinProbe finds no persistent index, findAutoJoinKey looks for an
equality between the current relation and an already bound relation in the ON
clause. The inner table is scanned once into a map keyed by groupKey of the
join column. Each outer row performs a map lookup; the full ON clause is still
evaluated for every candidate, so extra predicates stay correct.


## multi-index OR

buildOrPlan flattens a top-level OR and asks chooseIndex for each disjunct with
a copy of the query whose WHERE is that disjunct. If every branch yields a
usable index plan, queryWithIndex scans each plan and merges the rows by rowid.
The full OR condition is still evaluated by runQuery.


## skip-scan

buildSkipPlan accepts a composite index whose first constrained column is not
the first key column. distinctIndexPrefixes scans the index once for the
leading prefixes; scanSkipIndexPlan then seeks each prefix plus the constrained
suffix values and stops when either part differs. The normal WHERE evaluation
still filters every row.


## automatic_index

The connection pragma gates findAutoJoinKey in both queryJoin and EXPLAIN QUERY
PLAN. The default remains on; turning it off restores the nested-loop scan.


## date formatting and zones

strftimeFormat now returns a success flag so an unsupported conversion makes
the whole call NULL, as SQLite does. localtime moves the time into time.Local
for field formatting, while utc interprets the current fields as local and
returns the corresponding UTC instant. Date shifts use AddDate for calendar
year/month/day parts.


## timediff

timeDiffFunction parses both arguments, orders them, and advances the earlier
value by calendar years, then months, then days while each step stays at or
before the later value. The remaining duration supplies hours, minutes,
seconds and milliseconds. A non-negative result starts with `+`.


## printf

printf.go parses the conversion itself instead of passing the SQLite format to
Go fmt. It reads flags, width (including `*`), precision, then dispatches on the
verb. Integer conversions use the numeric prefix of text and blobs; `%q`, `%Q`
and `%w` implement SQLite's quoting rules; unknown verbs print nothing.


## STRICT indexes and triggers

STRICT rowid tables use the same b-tree and rowid storage as ordinary rowid
tables, so the previous refusal was unnecessary. CREATE INDEX and CREATE
TRIGGER now reject only WITHOUT ROWID tables. Strict value checks stay in the
insert and update paths.


## sqlite_dbpage

The virtual relation returns one (pgno, data) row for pages 1 through the header
page count. db.Page reads through the WAL and page cache, so the bytes agree
with C SQLite. Only reads are implemented.


## subsec and auto

dateArgs detects the `auto` modifier before parsing the numeric argument, so a
10-digit value becomes Unix seconds while larger values stay Julian days.
dateTimeFunction detects `subsec` and formats milliseconds for time, datetime,
unixepoch and strftime's `%s`.


## dbstat

dbstatRelation marks page 1 as sqlite_schema, walks every table and index
b-tree from its root, and records the owning name and path for each page.
Child paths use three hexadecimal digits. Leaf payload sums local payload bytes;
mx_payload keeps the full cell payload. Overflow chains are followed and
reported as overflow rows.


## real text

formatRealText picks plain decimal for magnitudes from 1e-4 up to (not
including) 1e17 and scientific notation outside it. An integral value gets a
trailing .0; scientific mantissas also get .0 when they have no decimal point.
This replaces Go's default %g spelling in text conversion.


## exact real text

formatRealText converts the exact binary rational to 18 significant decimal
digits, applies SQLite's 17-digit reduction when a shorter spelling converts
back to the same double, then rounds to 17 digits and trims zeros. The same
decoder backs printf's `%!.17g`.


## printf bang conversions

formatRealBang generalises the existing decoder to f, e and g. It picks the
retained digit count from the verb and precision, applies the 17-digit
round-trip reduction, rounds half away from zero, and strips trailing zeros
while keeping a decimal point. printf applies sign, width and case afterwards.


## JSON arrows

The lexer recognises `->` and `->>`, and the term parser desugars them to
internal json arrow functions in left-associative order. The function decodes
the document once, normalises a string key to `$.name` or an integer to `$[n]`,
and returns either JSON text or the SQL value.


## UPDATE view FROM

runUpdateViewFrom scans the view, then for each row finds the first matching
source row under the FROM WHERE. SET expressions evaluate against the combined
view and source row, and the INSTEAD OF UPDATE program receives the resulting
NEW row.


## DROP COLUMN FK ownership

An inline column REFERENCES is stored once on the column and once in the
table-level list. Dropping that column now recognises the inline form, removes
the matching table-level entry, and lets the column slice discard the inline
reference. Table-level and composite foreign keys keep the refusal.


## reverse unordered selects

selectQuery carries a reverse flag set by applyQueryDB. Each result-producing
path reverses its rows before applying OFFSET and LIMIT, so the pragma also
works for join, group, window and transaction queries. Compound arms get the
flag when each arm is queried.


## numeric and shifted dates

dateArgs recognises an integer or real first argument directly instead of
reading it as text, so Julian-day input works and the range check rejects years
outside 0000-9999. A following floor modifier clamps a month or year AddDate
result to the last valid day; ceiling keeps the normal overflow result.
Negative weekday values walk backwards.


## WITHOUT ROWID triggers

The trigger loader now keeps WITHOUT ROWID triggers instead of marking the
table blocked. Insert triggers already ran from insertWithoutRowid; update and
delete now fire BEFORE/AFTER programs around the primary-key delete and insert,
passing OLD/NEW rows without a rowid.


## WITHOUT ROWID secondary indexes

For a WITHOUT ROWID table, keyValues appends the primary-key columns instead of
a rowid, matching SQLite's index record layout. Insert and delete maintain each
secondary index; commit rebuilds a pending primary tree before pending secondary
trees. Secondary index rebuilds scan the primary tree and insert into the
index root.


## WITHOUT ROWID index reads

A secondary index entry for a WITHOUT ROWID table ends with the primary-key
columns. scanIndexPlan takes that suffix, calls getWithoutRowidRow to seek the
primary tree, and evaluates the WHERE clause on the declaration-order row.
Covering and intersection plans stay disabled for this table type.


## inner ON join order

The comma-join reorder now accepts ON clauses. Every ON term is split into AND
terms, its referenced relations are mapped through the new order, and the term
is attached to the latest level it needs or moved to WHERE when it only uses
the first relation. This preserves probe selection while changing loop order.


## WITHOUT ROWID covering scans

The coverage bitmap now includes the primary-key columns stored after the
indexed columns. withoutRowidCoverValues rebuilds a declaration-order row from
the index key alone, so no primary-tree seek is needed when every referenced
column is covered.


## implicit select aliases

parseSelectItem parses the expression and checks for exactly one remaining
identifier or string token. That token becomes the result label, so `a x` and
`count(*) c` behave like their `AS` forms. More than one trailing token remains
an error.


## general outer joins

For more than two relations with any outer join, outerJoinRows materialises the
relations and grows a left-deep result: matches survive, unmatched left rows
are NULL-extended for LEFT/FULL, and unmatched right rows are prefixed with
NULLs for RIGHT/FULL. The normal and window paths then reuse their projection
code over the materialised rows.


## inner join index hints

findJoinProbe now takes the current FROM item's indexedBy and notIndexed
settings. A hint restricts the probe index to that name, NOT INDEXED returns no
probe, and both settings suppress automatic index construction for the inner
relation.


## temporary ANALYZE

parseAnalyze keeps a schema-qualified name. MAIN routes `temp` and `temp.name`
to the private temporary database, which analyzes its own catalog and writes a
temporary sqlite_stat1. The planner treats `temp` as a local schema before the
attached-database branch.


## zipfile

zipFileRelation evaluates the module argument as a path, opens it with
archive/zip, and materialises one row per entry. OpenRaw supplies rawdata and
Open supplies data. The reported mode adds Unix S_IFREG/S_IFDIR/S_IFLNK bits
because FileMode.Perm alone omits them.


## in-memory ATTACH

Attach recognises an empty path, `:memory:` and `file::memory:`. It creates a
private temporary file, opens it with Create, and records it in attachedTemp.
Detach and Close close the database and remove the file and its sidecars.


## user functions

DB keeps a mutex-protected name -> arity -> UserFunction map. funcExpr.eval
evaluates its arguments, checks the database's registered functions before the
built-in scalar table, and reports a wrong-arity error when the name exists but
no arity or variadic entry matches.


## writable_schema flag

The pragma now stores its value instead of rejecting ON. RESET clears it. This
matches the reference behavior available through SQL: schema-changed rows are
not accepted through DML on sqlite_master, and no schema recovery path is
introduced.


## journal mode variants

DB carries the connection's journalMode independently of the page-1 header.
memory, truncate and persist are accepted as compatibility modes but still use
the rollback journal. off maps to delete because the 3.54 reference does. WAL
changes keep the existing checkpoint and page-1 rewrite path.


## cache size

pageCache.setMaxBytes updates the budget and evicts LRU pages. applyCacheSize
converts positive values from pages and negative values from KiB, with a floor
of eight pages. pragmaRows now routes any value form through execPragma before
reporting the getter.


## secure_delete

freePage zeroes a page added to a freelist bucket and the body of a new trunk
only when db.secureDelete is nonzero. With the default off, deleted payload may
remain in the file until the page is reused; VACUUM remains the purge path.


## synchronous

The synchronous connection setting gates journal-file, main-file and WAL
fsync calls. OFF skips them for speed and crash durability; the other levels
use the existing full-sync behavior.


## DISTINCT aggregate spill

Instead of snapshotting aggregate state, a group builder with a DISTINCT
aggregate spills raw rows, partitioned by group key. finishRawGroups replays
each partition through fresh accumulators, so the seen-value set remains exact
across the spill threshold.


## BackupTo

BackupTo dumps the source to SQL, creates a temporary target in the destination
directory, and atomically renames it over the requested path. The semantic copy
uses the same representation as VACUUM INTO rather than a raw page-image copy.


## user aggregates

aggExpr and windowExpr carry their DB pointer. aggState keeps a lazy
UserAggregate instance, and DLSTINCT aggregate groups use the raw-row spill so
state replay stays exact. computeAggregate and aggregateWindow create fresh
factories for their materialised paths. Registered names are also recorded in a
process-wide parser set so function calls become aggregate nodes.


## user collations

A process-wide registry maps names to comparison functions. compareIndexValue
consults it for text, and foldForKey stores the first value of each comparison
class as the canonical group/dedup key. Index metadata accepts registered names.


## ANALYZE sampling

analyzeIndexSample walks an index in key order, tracks distinct counts for
every prefix, and applies the analysis_limit skip-ahead rule. analyzeTable now
writes one average per key prefix. The row count is the index entry count,
matching the reference for full and partial single indexes.


## zipfile DML

execZipfileDML materialises the archive into a private temporary table, rewrites
the statement target to that table, executes it, then rebuilds the archive from
the remaining rows. The archive is written to a sibling temp file and renamed.


## JSON paths

jsonPath and jsonParsePath accept double-quoted keys after a dot and `#-N`
indices. The quoted key is decoded with strconv.Unquote; a relative index is
converted to the element position from the end.


## temporary schema metadata

splitPragmaSchema routes `PRAGMA main.x` and `PRAGMA temp.x` to the matching
database before parsing the pragma name. The temporary database carries an
isTemp flag so table_list labels its rows temp and adds sqlite_temp_schema.
Schema-qualified DDL with a temp prefix creates a temporary database and runs
the rewritten statement there.


## attached schema metadata

pragmaSchemaTarget resolves main, temp and attached aliases. The attached
database records its alias, so table_list labels its rows with that alias and
adds an alias|sqlite_schema row. Attach opens an existing file or creates a new
one when the path is missing.


## operators and Unicode text

concatLevel sits above term, so `||` binds tighter than multiplication and
division. qconcat returns NULL when either side is NULL. Modulo converts both
operands to integers and returns a real when either operand is real.
arithmeticNumber applies SQLite's numeric-prefix conversion to text and blob
operands before arithmetic. unistr writes code points directly, including
surrogate values, and unistr_quote switches to unistr(...) when a string holds
control characters.


## bitwise operators

bitExpr sits between arith and cmpExpr and loops over `&`, `|`, `<<` and `>>`
left to right, which is SQLite's shared precedence. qbit converts both operands
with castIntegerValue. shiftBits reverses a negative count and saturates at 64.
qbitnot and qneg change the unary operators; qneg now applies
arithmeticNumber so `-'6x'` is -6.


## sqlite_master rowid

masterRelation appends the b-tree rowid after the five visible columns.
joinTable carries rowidExtra, the index of that extra value, so rowid resolves
for a single materialised relation without appearing in SELECT *. Master
relations set rowidExtra to the visible column count.


## pragma_table_list rowid

pragmaTableFunction appends a synthetic rowid after the six table_list
columns. The table-function relation records rowidExtra, so rowid resolves to
that extra value and SELECT * stays at six columns.


## pragma rowids

pragmaTableFunction appends the row position after every result row, and the
table-function relation records rowidExtra. A join of more than one relation
uses plainJoinVals to cut the hidden value before flattening, so the following
relation keeps its offsets. A single relation keeps the extra value for rowid.


## table function rowids

jsonEachRelation appends the zero-based row position and generateSeriesRelation
appends the one-based position. The table-function branch records rowidExtra
for json_each, json_tree and generate_series, so rowid resolves for a single
relation and joins cut the hidden value.


## virtual table rowids

virtualTableRelation appends the page number for dbstat and sqlite_dbpage.
virtualRowidModule marks dbstat, sqlite_dbpage, generate_series, json_each and
json_tree as rowid-bearing, and the relation records rowidExtra so rowid works
without joining the hidden value into SELECT *.


## zipfile creation

createVirtualTable calls zipFileRelation before it stores the schema row. This
validates the path and archive at CREATE time instead of deferring the error to
the first SELECT.


## zipfile transactions

Tx.zipBackups holds the original bytes of each archive touched by a transaction.
backupZipfile records a path once. rollbackNoLock and savepoint restore write
the saved bytes back. Commit clears the map, and the outer Exec path routes
zipfile DML through the open sqlTx so backup and rollback apply.


## writable_schema master DML

execMasterDML copies the schema rows into a private temporary table, rewrites
the DML target, executes it there, then deletes the schema b-tree rows and
reinserts the resulting rows at their rowids. The transaction owns the change,
so rollback restores the old schema. The schema cookie is bumped.


## heap limits

applyHeapLimits takes the positive soft and hard limits, chooses the smaller and
calls debug.SetMemoryLimit. Go has no hard allocation cap, so hard_heap_limit is
a best-effort lower ceiling enforced through the runtime memory limit.


## compile options

compileOptionList is the single source for PRAGMA compile_options,
sqlite_compileoption_used and sqlite_compileoption_get. The list names options
the Go engine actually implements rather than the C build's feature flags.
module_list names the virtual table modules this engine accepts.


## temp_store_directory

The setter checks os.Stat and creates a probe file before storing the path.
ensureTemp and Attach use tempStoreDir for their private files. Spill files
already pass b.db.tempStoreDir to os.CreateTemp.


## data_version

Each DB records dataVersion and the FileChangeCounter it has seen. A commit
updates the seen counter without incrementing dataVersion. refreshDataVersion
reads the current counter from the latest WAL page 1 or the main header and
increments dataVersion when another connection changed the file.


## header refresh

Begin calls refreshForWrite, which reads the latest WAL page 1 or the main
header, updates page size, page count and cache state and adopts the current
WAL. A skipHeaderRefresh flag lets journal-mode switching change the header in
memory before Begin writes it.


## WAL read refresh

DB.Query calls refreshForWrite after taking the read lock when no transaction is
open. That reloads the current WAL and header, clears the page cache and updates
filePages, so a reader sees commits written after it opened.


## begin locking order

Begin acquires the in-process path lock and the file lock before refreshForWrite
and before db.tables, db.indexes, db.views and db.triggers. The fail closure
releases the file lock, path lock and DB mutex on every error path. This closes
the window where another writer could commit between the schema snapshot and
the transaction start.


## journal modes

writeTx.commit skips writeJournal for memory. finishJournal removes the file
for memory and delete, truncates it for truncate and clears the first eight
bytes for persist. recoverJournal treats a zero-size file or zero magic as not
hot, so the leftover file is harmless.


## persist journal limit

finishJournal takes journalSizeLimit. For persist it clears the magic first,
then truncates to the limit when the limit is zero or the file is larger.
Negative values keep the existing file.


## exclusive locking

setLockingMode takes the path mutex and file lock for exclusive mode.
readLock, readUnlock, Begin and Tx.releaseLock skip re-locking while
exclusiveHeld is set. Returning to normal and Close release the file lock and
path mutex.


## cell_size_check

pageView calls checkCellSizes for cached and freshly read pages when the pragma
is on. It locates the b-tree header at offset 100 on page 1 and validates every
cell offset against the pointer array end and usable page size.


## reads in a write transaction

DB.Query checks db.sqlTx first, then db.tx, and delegates to Tx.Query. Tx.Query
reads through the write transaction's page overlay, so uncommitted rows are
visible without taking the read lock.


## raw JSONB text

jsonbFromTextRaw validates strict JSON with encoding/json, then scans it again
to build JSONB directly. Strings are type 8 when they contain a backslash and
type 7 otherwise. Numbers are type 3 without a fraction/exponent and type 5
with one. Object order is the source order.


## busy_timeout

busyRetry wraps lock acquisition in a loop that retries ErrLocked with a 1 ms
to 10 ms backoff until busyTimeout milliseconds elapse. readLock, Begin and
exclusive-lock acquisition use it. A different error or an expired deadline is
returned unchanged.


## raw JSON5 text

jsonbFromJSON5Raw parses JSON5 directly into JSONB. It preserves number text,
classifies hex integers as type 4 and non-canonical decimals as type 6, and
uses type 9 for JSON5-only string escapes. jsonb() tries strict raw parsing
first and JSON5 raw parsing second.


## PRAGMA optimize

DB.Optimize opens a write transaction, reads the existing sqlite_stat1 index
names, and analyzes each table whose index set is not fully covered. The query
path handles the pragma before taking the read lock; the exec path calls the
same method.


## mmap_size

setMmapSize unmaps any previous mapping and maps min(requested, file size)
with syscall.Mmap on Unix. pageView checks the active WAL first, then copies
from the mapping when the page is covered, then falls back to ReadAt. Windows
and z/OS use a stub that leaves the normal read path.


## reserved bytes

Create validates Reserved against the page size and the 480-byte minimum usable
area, writes it into header byte 20, and starts the page 1 cell content area at
the usable size. The reader and writer already subtract header Reserved from
usable space.


## JSON byte offsets

json_each walks a parsed JSONB tree. Each object key and array element records
its byte offset, which becomes the row id. json_tree uses the key offset as the
parent id for descendants. jsonbSelectPath returns the selected node offset,
key, fullkey and parent path, so path-scoped roots match SQLite.


## incremental blob I/O

BlobHandle holds a copy of the current blob bytes. ReadAt serves the copy.
WriteAt replaces bytes in the copy and executes an UPDATE with the new blob
value, so normal constraint and index maintenance runs. The API rejects writes
past the original length, matching SQLite incremental blob semantics.


## page-image backup

PageBackup holds a read lock on the source and writes source pages to a
temporary file in the destination directory. Step copies pages through the
source page view, including committed WAL pages. Finish fsyncs, truncates and
renames the file into place.


## join cost estimates

reorderCommaJoin reorders only the inner prefix before the first outer join.
estimateFilteredRows lowers a table's base `sqlite_stat1` row count when a
single-table WHERE equality matches the first column of a BINARY index; the
average rows-per-distinct value becomes the estimate. Prefix ON terms are
rescheduled, while outer join ON terms keep their place.


## extension functions

base64 and base85 follow SQLite's direction rule: text is decoded to a blob and
a blob is encoded to text. The base85 alphabet is generated from digit values.
regexp compiles Go regular expressions; the SQL REGEXP operator passes the
pattern first. SHA1 uses crypto/sha1 and SHA3-256 uses a local Keccak-f[1600]
implementation to keep the go.mod language level.


## WAL index and partial checkpoint

wal.go keeps a process-wide cache keyed by path, size, modification time, page
size and salt. A matching cache returns the page offsets without rescanning
frames. CheckpointPages copies pages from the current WAL map into the main
file, tracks copied page numbers, syncs, and calls the full checkpoint when the
last page is copied.


## rtree module

rtreeColumnDefs parses the module argument list. CREATE VIRTUAL TABLE creates a
shadow ordinary table `name_data` with an INTEGER PRIMARY KEY id and REAL or INT
coordinates. virtualTableRelation scans that table. DML rewrites the target to
the shadow table, and rtree relations convert coordinate values to REAL.


## basic fts5

fts5 tables create `name_data(rid INTEGER PRIMARY KEY, columns TEXT...)`.
virtualTableRelation returns declared columns plus rowid. MATCH is a comparison
operator represented by qmatches; resolveExprJoin binds it to an fts relation,
and eval tokenises the row and runs a small AND/OR/NOT/phrase/prefix parser.


## IEEE754 functions

ieee754Parts and ieee754Float implement the mantissa/exponent decomposition
and reconstruction. Blob, integer-bit and adjacent-float conversions use
math.Float64bits and big-endian blobs. funcBytesText now formats reals with
formatRealText, so hex() and string conversions use SQLite's exact spelling.


## decimal scientific formatting

formatDecimalExp expands a big.Rat by long division until the remainder is zero,
derives the base-10 exponent from the integer or leading fractional digits, and
prints a signed mantissa with `%+03d` exponent. Text decimals use the existing
exact parser; real inputs use big.Rat.SetFloat64.


## fts3 and fts4

isBasicFTSModule names the three FTS modules. Creation, shadow SQL, DML routing,
MATCH binding and rowid handling use the same path as fts5. The shadow table
holds declared columns only; the implicit table rowid is the document id.


## SHA query and aggregate

sha3_agg is registered as a built-in user aggregate at DB init. Values are
encoded as N, I<8-byte big-endian>, F<8-byte bits>, T<len>:<text> or
B<len>:<blob>. sha3_query/sha1_query execute each raw statement and prepend
S<len>:<sql>, then R per row, using the same value encoding.


## SHA3 sizes

sha3SumBits derives the rate as 200-2*outLen and emits bytes from the final
Keccak state one at a time, so 224-bit output keeps its final partial lane.
sha3 and sha3_query validate the optional size argument.


## sha3_agg sizes

sha3_agg is parsed with an optional arg2. The user-aggregate Step receives both
values in the streaming and grouped paths. Final selects sha3SumBits from the
size argument, defaulting to 256.


## full text auxiliary functions

bm25, highlight and snippet take the table name token as their first argument,
so resolveExprJoin records the table on the function node instead of resolving
the name as a column. The query setup, prepareFTSAux, runs after the relations
are materialised: it finds the MATCH pattern of the same relation, parses it
into phrases in query order and, for bm25, walks the relation rows once for the
document count, the total token count and the document frequency of each
phrase.

The tokenizer now returns byte offsets with each token. Phrase instances are
sorted by column and position and merged into runs only when they overlap;
adjacent phrases stay separate, matching the C iterator. Snippet reproduces the
C window score, the sentence-start bonus (a full stop or colon followed by
whitespace) and the ellipsis rules. bm25 uses the C formula: inverse document
frequency clamped at 1e-6, k1 1.2, b 0.75, per column weights and the row token
count.


## full text tokenizers

The unicode61 tokenizer is a byte-offset scanner driven by an ftsTokenizer:
case folding uses the C tabled ranges (a binary search over the fold rules and
the offset table), diacritic removal uses the C diacritic index and character
table with the complex flag for mode 2, and combining marks are token
characters that the default mode drops. The ascii tokenizer walks bytes, folds
only A-Z and keeps high bytes as token characters. The tokenizer travels on the
joinTable and the MATCH node, and the auxiliary functions keep their own copy.

The hidden `rank` column resolves to an ordinary column node with an attached
bm25 spec, so it needs no extra slot in the row layout. A real column named
`rank` is preferred, and two full text tables without a qualifier are
ambiguous.


## full text content options

ftsOptionsFor parses content and content_rowid from the module arguments.
External content relation rows hold the content table columns for projection
followed by a hidden copy of the indexed text, then the rowid; contentless rows
hold NULL columns followed by the indexed text and the rowid. The join table
records the hidden layout, so MATCH and bm25 read the indexed text while
highlight and snippet read the projected columns, and a contentless table
returns NULL for both.

Command inserts are parsed before the shadow rewrite: parseFTSCommand reads
INSERT INTO ft(ft, ...) VALUES(...) and the handler rebuilds or clears the
shadow table. Because the shadow table has no rowid alias, an INSERT that names
rowid is parsed by parseFTSExplicitRowid and passed to the writer with an
explicit key.


## porter and trigram tokenizers

ftsStemPorter is the 1980 algorithm over bytes; characters outside a-z are
consonants, so words with other letters are usually left alone. The stemmer
runs after folding, which is why `café` and `cafe` share a stem, and it is
applied to query terms as well. The stemmer needed the `default: return`
branch of step 4, without which the stale suffix offset truncated words such
as "academy".

The trigram tokenizer folds every rune (case folding and optional diacritic
removal), keeps the byte offsets of the folded characters and emits one token
per window of three, including spaces. Token positions are window starts, so a
multi-trigram query word is an ordinary phrase and a phrase of k trigrams marks
characters p..p+k+1 when highlighted. A token that yields no tokens is a term
that matches nothing rather than an error, which is how fts5 treats a two
character word under trigram.


## rowid range plans

rowidBounds folds the AND terms of a WHERE clause into a lower and an upper
rowid bound. Only comparisons on the rowid (or its alias) with a constant
operand are used, and every other term is ignored, so the range stays a
superset and the full predicate is re-checked. IN becomes a min..max range.

The read path seeks with TableCursor.SeekRowid, which binary searches interior
keys (the maximum of each left child) and then the leaf. The write transaction
walks its decoded pages and prunes a child when the previous key reaches the
upper bound, because the left child of cell i holds keys up to c.key.

The same bounds drive UPDATE and DELETE, which used to scan the whole table for
any WHERE clause.


## affinity

affinityOfType maps a declared type to SQLite's five affinities. Storage
applies the affinity in applyBaseAffinity before generated columns run and in
applyGeneratedAffinity after, and the generated values see folded base values.
Comparison affinity is resolved once, when the expression is bound to its
relations: exprAffinity reads a column's declared type (or CAST/COLLATE),
comparisonAffinity combines the two sides, and the evaluator converts each
operand whose own affinity differs. The index and rowid planners convert
constants too, or a seek would use text against integer keys.

applyAffinityValue follows SQLite, not CAST: text that is not a complete
number is left alone, and an integer affinity folds a lossless real to an
integer.


## parameters and schema cache

qparam holds a parameter number and a pointer to the execution's
paramBindings. The lexer numbers bare ? placeholders and ?NNN across the
statement; statements parsed in pieces (INSERT value lists) renumber their
expressions in order. Binding walks the cloned statement and points each node
at the bindings, so no SQL text is rewritten and no parse is repeated.

UPDATE, DELETE and INSERT ... VALUES keep their parsed plans in a small bounded
cache keyed by the raw statement text. A plan is cloned per execution because
resolution and binding mutate it. RETURNING, subqueries, compounds and WITH
stay on the text substitution path.

The schema b-tree is read once per schema cookie and page count, and every
caller receives a deep copy so a write transaction can alter its own schema
without touching the cache. The header/WAL refresh compares the main and WAL
file size and modification time and skips the read, the header parse and the
page cache flush when nothing changed.

## decoding and projection

TableCursor.decodeLeafCell returns a sub-slice of the cached page when the
record has no overflow, because cached pages are immutable; a record that
spills still gets a fresh buffer. The page stays alive through the value
slices that reference it even if the cache evicts it.

tableValuesFromStored passes the decoded slice through when the record holds
every declared column, and runQuery keeps the scanner's slice because every
internal scanner allocates a fresh one per row. When the select list is the
table's columns in order, the scanned row becomes the result row, so a plain
scan allocates only the value slice per row.

## named parameters

scanParamRefs owns the numbering: ? and ?NNN count upwards, a named parameter
takes the next index the first time its name appears and reuses it afterwards.
The lexer implements the same rule for even, scanParamRefs assigns them in
textual order, which also matches the walk order.

Because SELECT items, WHERE, HAVING, JOIN ON and table function arguments are
parsed from separate pieces of text, each piece starts numbering at one;
renumberSelect walks the finished statement in textual order and numbers the
placeholders once. Statements with ?NNN keep the text path, where the explicit
numbers are authoritative, rather than relying on the walk order.

## full text introspection modules

fts4aux builds term counts by walking the target table's relation rows and
tokenizing each column with the table's tokenizer; `documents` counts the rows
containing the term in that column (in any column for the `*` row) and
`occurrences` counts instances. The row order fixes the rowids: term, then the
`*` row, then the columns.

fts3tokenize needs the text before rows can be built, so relation building now
receives the query and reads a constant equality on the `input` column from
the WHERE terms. Both the left and right operand order is accepted.

## WAL index sidecar

The log is append-only, so the map from page number to frame offset only grows.
The sidecar stores that map plus the checksum pair and the offset the last
reader reached. Loading it is one small file read instead of a frame-sized
read per page; the reader then continues the same checksum chain from there,
which also keeps torn-tail handling identical. Validation is by page size,
salt, recorded offset against the current log size, entry bounds and CRC32, so
a stale or damaged file is simply rebuilt.

## fsdir and tables_used

fsdir walks the display name and the file system path in parallel, so the two
argument form reports `name` and `name/child` while reading `dir/name`. Mode
bits are rebuilt from os.FileMode (type, permissions, setuid, setgid, sticky),
mtime is whole seconds and regular file contents become a blob.

tables_used is a token scan rather than a parse because it accepts anything a
prepare accepts: it collects CTE names first, then reads FROM and JOIN lists
(including commas and aliases), INSERT/UPDATE/DELETE targets, and expands
views recursively through the same scanner. Unlike the C module, rowids are
sequential; the set of rows is what matters, not the VDBE order.

## classification cache and page writes

stmtParamKind caches one byte per statement text: whether it is a parameterised
INSERT or UPDATE/DELETE that the plan caches can run. The cache is bounded and
cleared when full, and a named INSERT still falls back on the text path.

storePage rebuilt the page by zeroing it from the b-tree header to the end.
Only the header and the cell pointer array need clearing; the cell bodies live
at the end and any stale bytes there are never referenced.

## reading C r-tree tables

rtreeNodeRelation loads every `%_node` blob, reads the root's depth, and walks
entries: above depth zero an entry's 8-byte value names a child node, at depth
zero it is a rowid and the following pairs are the coordinates. Coordinates
decode from big-endian float32 bits for `rtree` and int32 for `rtree_i32`.
The presence of `%_node` selects this path; this engine's own trees keep the
flat `%_data` shadow table.

## writing C r-tree tables

rtreeRebuild is a bulk loader: it chunks the rows into leaves of at most
(nodeSize-4)/cellSize entries, groups the nodes into parents until one root
remains, assigns node 1 to the root and numbers the rest, then writes the node
blobs, the parent rows and the rowid mappings. Reading a whole tree before a
write makes INSERT, UPDATE and DELETE straightforward and keeps the invariants
local: a parent cell is exactly the union of its child's cells. The price is a
linear rewrite per statement; incremental split and merge can replace it later
without changing the format.

## incremental r-tree writes

rtTree caches the nodes a statement touches and writes them back at the end.
A split sorts the overflowing node's cells along the widest dimension of their
union and halves them, which keeps the tree valid without the R*-tree seed
search C uses; parents are updated by replacing the old child cell and adding
the new one, and the split repeats upward. The root case copies the halves into
two fresh nodes and turns node 1 into a new root one level deeper. Deleting a
row leaves sparse nodes alone but removes nodes that become empty and collapses
a root that ends up with one child.

Node ids are allocated by inserting an empty blob into the node table, whose
nodeno is an INTEGER PRIMARY KEY, and reading the automatic rowid.

## differential corpus

TestSQLCorpus splits the corpus at `-- CASE`, runs a statement through this
engine and the same statement through the C shell on another file, and compares
the text of the rows. DML that returns rows (RETURNING) counts as a query. The
expected text uses SQLite's real conversion, not Go's, so a value such as -0.0
compares as 0.0.

The fixes follow the findings: comparisons now return NULL when an operand is
NULL and the boolean operators follow three valued logic; a record fetched by
rowid is expanded to declared column order with generated columns computed,
which is what index key and projection code assumes.

## names, aliases and view writes

Result column names are a property of the statement, not of a row: the name of
a plain column is its declared name, an alias wins, and an expression keeps its
text unless it has one. The projection paths now fill the name list once,
before the scan, so an empty result carries names too.

`Query` with a DML statement runs the statement and returns no rows, which is
what a C caller sees: the statement has no result columns. A PRAGMA is handled
before the read lock because a stored setting needs a write transaction and
`integrity_check` opens its own read transaction.

An explicit table alias hides the table name in that scope, so `FROM t x`
cannot be qualified `t.`; the reference then belongs to an outer query, which
is how SQLite resolves a correlated subquery against a table of the same name.

A view insert collects its column list by running the view query (the same way
`viewTable` does) and fires the INSTEAD OF INSERT programs with the NEW row.

## probing a rowid join and replacing a leaf cell

A join condition on the inner rowid needs no secondary index: the table b-tree
is itself that index. The probe keeps one table cursor per join level and calls
`SeekRowid`, which reuses the cursor's page stack, so a seek allocates only the
decoded row. The parsed page cache inside the write transaction holds a copy of
every cell, so an in-place cell write updates that copy as well, and the
replacement falls back to delete plus insert when the new cell does not fit the
page, because only that path splits.

## affinity without allocation

A declared type rarely changes, but the store applies its column affinity to
every value, and upper-casing the type string allocated on each call. The scan
compares ASCII case in place, so the hot path allocates nothing. The rule is
unchanged, and a test compares it with the previous spelling over a wide set of
type names.

An experiment with a SQLite style free-space page layout (cells placed below
the content area, holes left behind removals, a relayout when the pages could
not tile the content area) was reverted: it helped appends by a sixth of their
time but cost more on mixed write traffic, and it did not change the ratio to
C.

## row values

A row value has no value of its own: `qrow` holds its items and refuses to
evaluate. Only a comparison and an `IN` list consume one, so the comparison
code evaluates the two item lists itself and applies the scalar comparison
rules per column. That is also why a bare row value in a select list is an
error: nothing would consume it.

## O(1) page fit and a cached placeholder scan

`fits` used to sum every cell's bytes before each insert, which is linear in
the cells of the leaf and runs once per row. The page keeps that total now and
every mutation adjusts it; a page built by a caller from a cell slice is marked
untracked, so the first `fits` sums it once instead of trusting a stale zero. A
test compares the total with the cells after each write, which is the invariant
the fit decision depends on.

The insert plan path also checked for named placeholders by scanning the
statement text on every execution. The classification cache already keys on the
text, so the answer lives there as one more bit.

## row values and subqueries

The expansion of a non-correlated IN subquery runs before the parser, so it
cannot ask the parser whether the left operand is a row value. It scans the
text backwards instead: skip `IN`, an optional preceding `NOT`, then match the
parenthesis and look for a top level comma. When it finds one, each result row
is written as a record blob literal, and the row comparison in `inExpr`
decodes it. A correlated IN subquery takes the same route: its placeholder
holds a record per result row.

## materialising a derived UPDATE source

`runUpdateFrom` already knew how to drive an update from a table. A derived
source is turned into a table instead of teaching the executor about rows: the
statement is scanned for a top level `FROM (`, the subquery text and alias are
cut out, and the remainder is rewritten to `FROM "alias"`. The subquery runs
once into a table of that name inside the update transaction, which also gives
SQLite's snapshot rule for free, and the table is dropped before the commit.

## dumping module rows and creating an archive

A virtual table owns its storage, so a dump that skips shadow tables must replay
its rows through the table itself. A full text table takes `rowid` plus its
columns and re-indexes on insert; an r-tree takes its declared columns
positionally and rebuilds the node tree.

The zipfile module opens the archive lazily: a missing file is an empty
archive, and the first write creates it, which matches the C module. The write
path already produced a temporary file and renamed it, so only the read paths
needed to treat the missing file as empty.

## sharing a write-ahead log with C

The log format is the contract, and the two engines already agree on it: a C
library reads frames written here, checks the chained checksums and copies the
committed pages, and this engine replays a log left by a killed C writer. Each
side keeps its own page map, so the second engine pays for parsing the log once
per open, which is what the sidecar avoids within this engine.

The exclusion comes from the database file lock, not from the log: while this
engine holds a write transaction, a C writer asks for a lock it cannot get and
reports `database is locked`.

## sharing an insert plan instead of cloning it

A cached insert plan used to be cloned per execution because binding writes the
arguments into its parameter nodes. A plan made only of literals and parameters
needs no clone: the value list becomes a small descriptor (literal or argument
index) and binding fills the row from the caller's arguments, so the plan is
immutable and shared. Plans holding expressions keep the clone.

Trigger rows and the changed column map are only meaningful to trigger
programs, so they are built when the table has one. The record encoder writes
through buffers owned by the write transaction; a caller that keeps the bytes
copies them, and the cell builders copy into the page.

## describing the plan the executor runs

The plan description is generated from the same helpers as the executor, so it
must use the same branches: the rowid bound of a table, the rowid of an inner
join, and whether the chosen index already orders the rows. A description that
omits them tells the caller the executor is doing something it is not.

A join condition does not have to sit in an ON clause: SQLite treats a WHERE
equality between two tables as a join constraint, and so does this engine now.
The probe narrows the inner rows and the WHERE is evaluated again, so the
result cannot change.

## walking an index backwards

An index is stored in one direction, so a descending request can be answered by
reading it from the end. The cursor gained a reverse state per page: the page
is entered at its right-most child, then each key with the child below it,
which is the in-order walk mirrored. The planner only takes this path when the
requested direction is the opposite of every index column and no equality
prefix or range applies, because the forward seek logic assumes ascending
bounds.

## the journal file at commit

A transaction holds the original page images in memory and writes them to
`<db>-journal` only when it commits, in SQLite's format: a 512 byte header with
the magic, page count and sizes, then one page number and image per undo page.
The C library replays that journal the same way, which a test checks by leaving
the journal beside an unmodified database copy. A journal whose header is not
hot (persist mode leaves one behind) is ignored, because the header check
decides whether a journal can be replayed.

## grouping from an index

The grouping phase evaluates expressions over a row, so it needs no columns the
query does not read. When an index holds all of them, the scan runs over the
index and the reconstructed row carries those columns, which removes every
table fetch. The check that decides whether an index covers a query used to
refuse grouped queries; it now walks the group, HAVING and aggregate arguments
too, and the grouping phase is fed the index scan through the same scan interface
it already used.

## one index edge

The smallest value of an indexed column sits on the left-most leaf of its index
and the largest on the right-most, so a query that only asks for it needs one
cursor step. The detection is deliberately narrow: a single select item that is
one `min`/`max` of a plain column with an index key first, and no WHERE,
DISTINCT, FILTER or aggregate ORDER BY. Anything else falls back to the general
aggregate path, which is what bounds and multiple aggregates need.

## walking a table backwards

A table b-tree differs from an index b-tree: interior cells carry only a child
pointer and a separator key, no payload. The reverse walk therefore visits the
right-most child, then the child of the last cell, and so on, emitting only the
leaf cells; the mirror of the forward walk with the separator keys skipped.
Rows are stored in rowid order, so a scan serves `ORDER BY rowid` in either
direction, which removes the sorter for the common ordering of an
`INTEGER PRIMARY KEY` table.

## a range backwards

The rowid range scan positions with `SeekRowid` and walks forward; the reverse
form starts at the end of the table and stops when the rowid falls below the
lower bound, skipping rows above the upper bound. For a narrow range near the
end that reads little, for a range in the middle it reads the rows above it,
which is still one sequential pass and never a sort.

## pruning an r-tree by its boxes

Every node blob holds an entry count and, per entry, an id and the bounding box
of that entry (a child node above the leaves, a row on a leaf). A search box
therefore decides which subtrees to visit before any row is read: an entry is
skipped when its minimum exceeds the box maximum or its maximum falls below the
box minimum on any bounded axis. The predicate is re-applied afterwards, so a
looser box costs only work, never wrong rows.

## lazy node reads

Pruning decides from a parent's entry box whether a child is worth opening, so
loading every node blob up front defeats it. The walk now fetches a node by its
rowid from the node shadow table the first time it needs it and caches it for
the rest of the search; a pruned search therefore reads only the nodes on the
paths it takes.
