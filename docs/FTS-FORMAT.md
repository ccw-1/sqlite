# Full text storage: what C writes, what this engine writes

This note records the measured layout of an fts5 table written by SQLite
3.54.1, what this engine stores instead, and a plan for closing the gap. It is
the reference for the one remaining file format difference.

## What C SQLite creates

`CREATE VIRTUAL TABLE ft USING fts5(body)` creates five shadow tables:

```sql
CREATE TABLE 'ft_config'(k PRIMARY KEY, v) WITHOUT ROWID
CREATE TABLE 'ft_content'(id INTEGER PRIMARY KEY, c0)
CREATE TABLE 'ft_data'(id INTEGER PRIMARY KEY, block BLOB)
CREATE TABLE 'ft_docsize'(id INTEGER PRIMARY KEY, sz BLOB)
CREATE TABLE 'ft_idx'(segid, term, pgno, PRIMARY KEY(segid, term)) WITHOUT ROWID
```

`ft_config` holds `('version', 4)` (version 4 is the current index format).
`ft_content` holds one row per document with the declared columns; a
contentless table (`content=''`) has no `_content` table, and an external
content table (`content='tbl'`) has none either.

`ft_data` holds the index blocks. After two documents,
`INSERT INTO ft VALUES('alpha beta'),('gamma alpha delta')`:

| id | length | hex |
| --- | --- | --- |
| 1 | 2 | `0205` |
| 10 | 12 | `000000000101010001010101` |
| 137438953473 | 50 | `0000002E0630616C706861010202010203010462657461010203010564656C7461020204010567616D6D61020202040D090A` |

The id encodes a segment and a page. From `fts5_dri` in the source:
`id = segid<<37 | dlidx<<36 | height<<31 | pgno`, where `dlidx` marks a
doclist-index page and `height` its level. `137438953473 = 0x2000000001` is
segment 1, page 1 (the first leaf of the first segment), and
`274877906945 = 0x4000000001` is segment 2, page 1. Id 1 is the averages block
(one varint average per column) and id 10 is the structure block.

The structure block `000000000101010001010101` decodes as one level with one
segment, whose page count and write cursor follow; fts5 rewrites it on every
commit. The leaf block starts with a 4-byte big-endian length of the page data
(`0000002E` = 46), then the leaf page: a term length and its bytes
(`06 30` in the dump is a varint length of 1 and `'a'...`), followed by a
position list, then the next term, and the docid lists are shared through the
prefix compression fts5 uses.

`ft_idx` maps the first term of each leaf page to that page
(`(segid, term, pgno)`), which is how a term is found without scanning every
block. `ft_docsize` holds one blob per document: a varint per column with the
token count (the dump shows `02` and `03` for one and two tokens in the single
column).

## What this engine writes

`CREATE VIRTUAL TABLE ft USING fts5(body)` creates one shadow table:

```sql
CREATE TABLE "ft_data"("body" TEXT)
```

Each row is a document's text, keyed by document rowid. There is **no
persistent index**: `MATCH` tokenises the query, scans `ft_data`, tokenises
every document and compares, which is correct but linear in the table size.
The `bm25`, `highlight` and `snippet` functions read the same rows.

The C library cannot construct such a table (`vtable constructor failed`),
which is why a database holding a full text table is not portable.

## Structure record (block id 10)

A V1 record starts with a 4-byte configuration cookie followed by varints for
the level count, the segment count and the write counter; each level then holds
a merge count and a page total, and each segment a 16-bit id, first page and
last page. With two segments after 500 inserts the blob decodes as
`cookie 0, levels 1, segments 2, write 3, level 0: merge 0 pages 2,
segment 1 pages 1..1, segment 2 pages 1..2`.

V2 records start with a 4-byte configuration cookie, then the magic
`FF 00 00 01`, then varints: level count, segment count, write counter. Each
level follows with a varint merge count and a varint page total, then one entry
per segment: segment id, first page number, last page number, origin 1, origin
2, tombstone page count, tombstone entry count and entry count (the last five
only in V2 records). Version 4 uses V2.

## Leaf page layout (block id `(segid<<32) | pgno`)

A leaf page is written with a 4-byte header: bytes 0..2 hold the offset of the
first rowid list, bytes 2..4 (`szLeaf`) the end of the term and doclist area.
Term and doclist data follow, and after it the page index: a varint first-term
offset followed by 16-bit offsets of each term. `szLeaf` equals the page length
when there is no page index. A leaf with no terms has `szLeaf >= length`.

The term area stores, per term, a varint prefix length shared with the previous
term (absent for the first term of a page), a varint suffix length, the suffix
bytes, the doclist and, for a term whose doclist continues on the next page, a
rowid list that bytes 0..2 point at.

The doclist is a sequence of entries: a varint rowid (absolute for the first
entry of a term, a delta after it) followed by a varint whose low bit is the
"deleted" flag and whose upper bits are the position-list byte length, then
that many bytes of position list.

A position is a 64-bit value: the column in the high 32 bits and the offset in
the low 31. Each varint stores `(value - previous + 2)`; the low 31 bits carry
the offset delta and the high bits stay from the previous value, while a varint
`1` introduces the high part explicitly (then a 32-bit high value and a new
offset + 2). A decoded position list reproduces the `fts5vocab` instance
table's (term, document, column, offset) rows exactly.

A doclist can be split at a page boundary, and the split may fall **inside**
an entry: a page that continues a doclist holds the tail of the split position
list from offset 4 up to the first rowid offset in bytes 0..2, then rowid
entries from there to the first term offset (or to `szLeaf` when the page holds
no terms at all, in which case `szLeaf` equals the page length). Measured: after
3000 documents with a repeated term, pages 1 to 6 carry terms and pages 7 to 11
carry continuations, with the first rowid offset equal to 5 on each (one byte of
a split position list precedes the rowids).

**This engine no longer writes continuation pages.** The C library calls the
form written here corrupt (`fts5IndexCorruptRowid`, "corruption found reading
blob ... from table ft") although this engine reads every term from such a page
and answers every query from it. The C library's own continuation pages carry a
first rowid offset of 5, not 4: the cut can fall inside an entry, so one byte of
the split position list precedes the rowids. Rather than reproduce that splitter,
`fts5PackSegmentInfo` keeps a term and its whole doclist on one page. It closes
the page before a term that would not fit, and a doclist longer than the target
size gets a page of its own. C reads a leaf page by its recorded length, so an
over-long page is valid: a table with one term in 4000 documents rebuilds to
pages of about 1.5 KiB, C reports `integrity_check` ok and finds all 4000 rows.
`szLeaf` is a 16-bit field, so a page that a term cannot be described in reports
`errFTSPageTooLarge` and the rebuild and append paths pack fewer documents at a
time until it fits.

Following a continuation: the first rowid written on a page is **absolute**, not
a delta (the writer records it in full when it starts a page), so a reader that
keeps the delta chain running is off by the previous page's last rowid. The
position list of the single entry a page cut in half cannot be finished
reliably from the tail alone (the split falls on a varint boundary but the
entry's remaining bytes are interleaved with the next entry's), so this reader
reports that entry's rowid without positions and counts it in
`positionsSkipped`.

**The delete flag is merge metadata, not a verdict on the document.** An entry whose position-list
size word has bit 0 set is a posting a merge should drop, but it is still a posting: the C library's
query path emits it like any other. What decides whether a document exists is whether it has a
`%_docsize` row. A delete removes that row, a segment can keep a copy of an id it no longer covers,
and a later insert can reuse the id in a segment of its own. A reader therefore answers from the
size rows (or, on a `columnsize=0` table, from the last occurrence in the structure, oldest segment
first) and keeps reading the positions of flagged entries. Our rebuild and postings-rewrite paths
refuse to edit an index that carries markers and rebuild instead, which is what a merge would do.

**A page's terms must be in sorted order.** fts5 writes a page in the order it is
given and its reader scans that page's terms from the beginning, stopping when it
passes the search term. A page whose terms are out of order therefore loses every
term after the first one that is out of place: the C library returns no rows for
them and `PRAGMA integrity_check` reports the page as corrupt, while a reader that
does not rely on the order (this engine's) reads it back exactly. Two lists that
are each sorted are not sorted when concatenated, which is how a rewritten index
built from several segments went wrong. `writeFTS5Segments` now refuses an
unsorted list.

**Every stored term starts with a one-byte index selector.** The value is the
character `'0'` for the main term index and another digit for a prefix index,
so a term stored as `30 79 61 6B` is `'0'` + `yak`. The vocabulary table strips
that byte; a reader must too. A page for one document holding `zebra yak`
decodes as szLeaf 22, page index `04 08`, first term (`04`, "0yak") and second
term (prefix 1, length 5, "zebra"), each with doclist `1` (a rowid) and its
position list size.

## Building blocks still needed for reading

- the doclist varint encoding (rowid deltas, then per rowid a position-list
  size and its column/offset entries),
- merging the same term across the segments of a structure,
- the doclist index pages (`FTS5_DLIDX_ROWID`), which make long doclists
  seekable,
- tombstone pages, which V2 records reference per segment.

## Why closing the gap is a project

The index is a structure of levels and segments, each segment a list of pages:

- `%_data` blocks: the averages block, the structure block, and leaf pages that
  pack terms with prefix compression, position lists (column and offset
  bitfields) and docid delta lists. Page boundaries are decided by a merge
  policy, not by rows.
- `%_idx`: one row per leaf page with its first term, maintained on every
  write.
- `%_docsize` and `%_config`: the per document token counts and the version.
- Reading means parsing the structure, walking the segments, and merging the
  per segment position lists in docid order; writing means the reverse plus
  segment merges and the incremental "merge one level" heuristic.

## Status

Step 1 of the plan below is partly done: a table written by C is now **read**.
Its documents come from `%_content` (or the external content table) and
`MATCH`, `bm25`, `highlight` and `snippet` scan those documents, ignoring the
`%_data` index blocks. A contentless table written by C has no documents to
scan and is refused with a clear message, and a write to a C-written table is
refused because this engine cannot maintain the C index. What remains for the
reader is parsing `%_data` so that a search is index-accelerated rather than a
scan.

## Plan

1. **Reader.** Parse the structure and leaf blocks of a C-written table and
   answer `MATCH`, `bm25`, `highlight` and `snippet` from the index instead of
   scanning. (Reading the documents through `%_content` is done; the index
   parse is not.) A C-written file is the fixture. This alone makes a database
   written by C readable here without the private table.
2. **Writer.** Produce the same blocks for inserts, deletes and merges, so the
   C library can construct and query a table written here. `rtree` is the
   precedent: it was moved to the C node format the same way.
3. **Retire the private table.** Keep the document text in `%_content` (the
   format already has it) and delete the `<name>_data` table from new tables;
   a migration can rebuild an old table from its text.
4. **Tests.** A shared fixture written by C must answer the same rows here; a
   file written here must pass the C library's `integrity_check` and its
   `MATCH`. `rtreecheck` shows how a module check is used as evidence.

Reference: `ext/fts5/fts5_index.c` (structure encoding and page packing),
`ext/fts5/fts5_storage.c` (the `%_data` reader and writer) and
`ext/fts5/fts5Int.h` in the 3.54.1 source tree.
