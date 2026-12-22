# The write-ahead-log index file (`-shm`) and byte-range locks

## Status

The engine implements the SQLite-format `-shm` region and C's byte-range lock
protocol. Every writable WAL handle publishes the region, readers hold read
marks, writers hold C's shared byte range plus the `-shm` write byte, and
checkpoints take all the `-shm` bytes. The whole-file lock remains the fallback
for rollback journals, a missing or stale region, a full mark table, and failed
mark acquisition. The fallback stays in place while failure-injection coverage
grows.

## Why the region matters

The engine originally kept its own cross-process page map in `<db>-wal.idx` and
locked the whole file with `F_SETLK`. Both approaches worked, but the C library
did not see the engine's index, and the engine did not see C's `-shm`. A
whole-file lock also made a reader wait for a writer in WAL mode, where C lets
both run concurrently.

Sharing the file with C requires the `-shm` region and C's per-byte lock ranges.

## The region

`testdata/shmprobe.c` copies the region while the C library holds a WAL database
open, and `TestSHMRegionLayout` checks every field on every run. The region is a
memory-mapped structure, so the header integers are **native-endian**, not
big-endian.

| offset | contents |
|---|---|
| 0 | iVersion (3007000) |
| 4 | unused |
| 8 | iChange |
| 12 | isInit (u8), bigEndCksum (u8), szPage (u16) |
| 16 | mxFrame |
| 20 | nPage |
| 24 | aFrameCksum[2] |
| 32 | aSalt[2], from the WAL header |
| 40 | aCksum[2] of the header fields above |
| 48 | a second copy of the 48-byte header |
| 96 | nBackfill |
| 100 | aReadMark[5], one per reader slot |
| 120 | aLock[8] |
| 128 | nBackfillAttempted |
| 132 | unused |
| 136 | aPgno page map, u32 each, for the first hash block |
| 16384 | aHash, 8192 u16 slots |
| 32768 | next 32 KB index page: aPgno followed by aHash |

The first hash block indexes `HASHTABLE_NPAGE` frames and shares its page with
the 136-byte header. A hash slot N names frame N, and the page number is
`aPgno[N-1]`. A slot of zero is empty. The hash function is `(P*383) & 8191`,
with linear probing, and a slot holds a frame number from the block's `iZero`.

## Lock byte protocol

C takes one shared lock per read transaction on byte 1 + readMark, and separate
bytes for writing, checkpointing and recovery. Replacing the whole-file lock
means implementing those ranges exactly, plus the read-mark protocol that keeps
a reader's snapshot valid while a checkpoint advances nBackfill.

The lock bytes start at 120 (`UNIX_SHM_BASE` in the C VFS,
`(22+SQLITE_SHM_NLOCK)*4`). Index 0 is the write lock, 1 the checkpoint lock, 2
the recovery lock, and 3 to 7 are the five reader locks. `lockSHMByte` and
`unlockSHMByte` take those ranges on Unix and Windows. Against a C holder:

* a reader holds one read lock (index 4 for a single reader), and this engine's
  shared lock on the same byte succeeds, so shared reader locks are compatible;
* a writer holds index 0 exclusively (even a shared lock is refused there) and
  also a read lock.

## Implemented pieces

1. `parseWALIndex` in `shm_read.go` validates iVersion, native-endian fields,
   the page size, both header copies and the header checksum, and returns the
   frame-to-page map.
2. `buildWALIndex` reproduces the C library's region byte for byte for the same
   WAL, except for the read marks, lock bytes and checkpoint counters.
3. Byte-range lock primitives are wired into the pager and verified against the
   C library's reader and writer.
4. `acquireSHMReadMark` picks the mark closest to mxFrame, sets an unused one
   under the exclusive lock, holds it shared, and re-checks the header and the
   mark. It shares a C reader's mark in the fixture.
5. `walIndexForWAL` builds a region for a log this engine wrote, and the C
   library reads that database with the region in place. The writer initializes
   the checkpoint block the way the library does after recovery.
6. Readers, writers, locks and read marks are wired into the pager.
   `<db>-wal.idx` remains the fallback, and checkpoints stop at the lowest mark
   in use. Alternating writers and readers across engines pass on both hosts.

An incorrect `-shm` is worse than none: SQLite rebuilds a missing one but trusts
a present one.

## Soak coverage

The SHM, shared-WAL and C-reader tests passed 1000 local runs on each of the
3.56 and 3.54 oracles. The race build passed 100 runs, and pok56 passed 200
runs. The whole-file lock fallback remains in place until more failure-injection
coverage accumulates.
