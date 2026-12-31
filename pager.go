// Package sqlite reads and writes SQLite 3.54.1 database files in pure Go.
//
// The on-disk format is SQLite's own. A file this package creates opens with
// the SQLite 3.54.1 shell and passes PRAGMA integrity_check, and a file SQLite
// creates reads back here. The API is deliberately lower level than
// database/sql: DB, Table, Value, Tx and a small SQL front end for CREATE TABLE
// and INSERT.
//
// See DESIGN.md for the format, transaction and performance decisions and
// docs/ for the driver, benchmark and compatibility notes.
package sqlite

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

const (
	magicSize  = 16
	headerSize = 100
	// maxPageSize is the largest SQLite page size. A page size field of 1
	// encodes 65536, which does not fit in the 16-bit header field.
	maxPageSize     = 65536
	minPageSize     = 512
	defaultPageSize = 4096
)

// TextEncoding is the header text encoding field.
type TextEncoding byte

const (
	EncUTF8    TextEncoding = 1
	EncUTF16LE TextEncoding = 2
	EncUTF16BE TextEncoding = 3
)

func (e TextEncoding) String() string {
	switch e {
	case EncUTF8:
		return "UTF-8"
	case EncUTF16LE:
		return "UTF-16le"
	case EncUTF16BE:
		return "UTF-16be"
	}
	return fmt.Sprintf("unknown(%d)", byte(e))
}

// Header is the 100-byte database header.
type Header struct {
	PageSize          int
	WriteVersion      byte
	ReadVersion       byte
	Reserved          int
	MaxPayloadFrac    int
	MinPayloadFrac    int
	LeafPayloadFrac   int
	FileChangeCounter uint32
	PageCount         uint32
	FreelistTrunk     uint32
	FreelistPages     uint32
	SchemaCookie      uint32
	SchemaFormat      uint32
	DefaultCacheSize  int32
	LargestRootPage   uint32
	Encoding          TextEncoding
	UserVersion       uint32
	IncrVacuum        uint32
	ApplicationID     uint32
	VersionValidFor   uint32
	SQLiteVersion     uint32
}

// JournalMode reports which journal the header advertises.
func (h Header) JournalMode() string {
	switch {
	case h.ReadVersion == 2 || h.WriteVersion == 2:
		return "wal"
	case h.ReadVersion == 1 || h.WriteVersion == 1:
		return "delete"
	}
	return "unknown"
}

// DB is an open database file. Reads are safe for concurrent use by multiple
// goroutines: a page read returns a shared immutable image from the page cache,
// so callers must not modify the bytes it returns. A write transaction takes the
// database lock and uses its own page cache, so it may not run beside a reader on
// the same DB value.
type DB struct {
	path      string
	r         io.ReaderAt
	closer    io.Closer
	f         *os.File
	writable  bool
	size      int64
	hdr       Header
	pageSize  int
	usable    int
	filePages int
	// wal holds the committed pages of a write-ahead log beside the file, so
	// the reader sees the last commit rather than the last checkpoint.
	wal   *walLog
	cache *pageCache
	// gens holds committed page images by generation, so a reader can pin the view it
	// started in and keep reading it while a writer commits.
	gens *genStore
	// readGen is the generation the current statement reads through, or nil when the
	// statement reads the current state.
	readGen           *pageGen
	pathLock          *pathLock
	lockKey           string
	walAutoCheckpoint int
	groupSpillGroups  int
	recursiveTriggers bool
	cacheSize         int64
	synchronous       int
	tempStore         int
	busyTimeout       int
	foreignKeys       int
	queryOnly         int
	autoVacuum        int
	secureDelete      int
	trustedSchema     int
	writableSchema    int
	// ftsTokenCache holds, per table, the token lists of the documents a
	// contentless table written by another engine holds only in its index. The
	// relation fills it and the join table that names the table consumes it.
	ftsTokenCache map[string]map[int64][][]string
	// ftsPostingsDrop chooses how a document delete reaches the inverted index: rewrite
	// the postings, or rebuild the index from the content. Per database rather than a
	// package variable, so a test can compare the two paths while other tests run.
	ftsPostingsDrop bool
	// ftsStats counts what the full text index filter let through, for the tests.
	ftsStats ftsStats
	// ExplainPreupdateHook makes EXPLAIN show the extra Delete and the
	// preupdate-hook record metadata that a C build with ENABLE_PREUPDATE_HOOK emits.
	ExplainPreupdateHook bool
	// ExplainINCopyAffinity makes EXPLAIN show the Copy/Affinity/IsNull sequence
	// that SQLite 3.56 and later use for an IN-list probe on a non-BLOB column.
	ExplainINCopyAffinity bool
	// ExplainRowidKeyCollation makes compound EXPLAIN key descriptions include the
	// BINARY collation marker that SQLite 3.56 and later emit for rowid keys.
	ExplainRowidKeyCollation bool
	// rtreePrune records the node counts of the last pruned r-tree walk, for the tests.
	rtreePrune rtreePruneStats
	// checkpointGate is the seam a test uses to play a checkpoint in another process, which the
	// in-process snapshot counter cannot hold off. It lives on the database so parallel tests do
	// not share it.
	checkpointGate bool
	// sharedWAL publishes the wal-index on commit, so a C connection that has the region
	// mapped sees this engine's commits.
	sharedWAL bool
	// ftsRebuilds and ftsMerges count full index rebuilds and narrow segment merges, so
	// a test can show that appending a document does not rebuild the index every time.
	// Per database for the same reason: parallel tests must not perturb each other.
	ftsRebuilds atomic.Int64
	ftsMerges   atomic.Int64
	// pragmaMu guards pragmaValues, which a statement reads while another goroutine
	// may set one.
	pragmaMu     sync.Mutex
	pragmaValues map[string]int64
	// refreshMu serialises the WAL and header refresh, which swaps db.wal: a
	// statement holds it for reading (shared) and a refresh takes it exclusively.
	refreshMu        sync.RWMutex
	tempStoreDir     string
	mmapSize         int64
	journalSizeLimit int64
	lockingMode      string
	journalMode      string
	maxPageCount     uint32
	stmtMu           sync.Mutex
	stmtCache        map[string]*selectQuery
	schemaMu         sync.Mutex
	schemaCookie     uint32
	schemaPages      int
	schemaValid      bool
	tablesValid      bool
	indexesValid     bool
	schemaEntries    []Entry
	schemaTables     []*Table
	// indexStats caches the ANALYZE statistics until the file changes.
	indexStats        map[string]*indexStat
	indexStatsCounter uint32
	indexStatsCookie  uint32
	indexStatsValid   bool
	schemaIndexes     []*Index
	refreshStamp      refreshStamp
	refreshValid      bool
	dmlMu             sync.Mutex
	updatePlans       map[string]*updatePlan
	deletePlans       map[string]*deletePlan
	insertPlans       map[string]*insertPlan
	kindMu            sync.Mutex
	stmtKinds         map[string]uint8
	funcMu            sync.RWMutex
	userFuncs         map[string]map[int]UserFunction
	userAggs          map[string]map[int]UserAggregateFactory

	mu    sync.Mutex
	tx    *Tx
	sqlTx *Tx
	// sqlTxImplicit marks a transaction that OPEN SAVEPOINT started, which SQLite
	// commits when its outermost savepoint is released.
	sqlTxImplicit     bool
	attached          map[string]*DB
	attachedTemp      map[string]string
	attachedOrder     []string
	temp              *DB
	tempPath          string
	isTemp            bool
	attachedAlias     string
	attachedTxs       map[*DB]*Tx
	changes           int64
	totalChanges      int64
	lastRowid         int64
	dataVersion       int64
	dataVersionSeen   uint32
	skipHeaderRefresh bool
	exclusiveHeld     bool
	cellSizeCheck     int
	mmapData          []byte
	// snapStamp is set on the read-only handle a stream uses for its snapshot.
	snapStamp *snapStamp
	// snapRelease unregisters a snapshot when the handle is closed.
	snapRelease func()
	// writerCounted marks a writable handle counted in its path's writers, and
	// refreshGen is the writable-open generation this handle last refreshed at.
	writerCounted   bool
	refreshGen      int
	walCheckpointed map[uint32]bool
}

// Open opens path for reading and, when the process may write it, for writing.
// A hot rollback journal is replayed before the header is read.
func Open(path string) (*DB, error) {
	return openDatabase(path, false)
}

// OpenReadOnly opens path for reading only. A write through the returned handle
// fails with ErrReadOnly, which is what ATTACH 'file:...?mode=ro' needs.
func OpenReadOnly(path string) (*DB, error) {
	return openDatabase(path, true)
}

func openDatabase(path string, readOnly bool) (*DB, error) {
	if err := checkDBFileTag(path); err != nil {
		return nil, err
	}
	pl, lockKey := acquirePath(path)
	var f *os.File
	err := os.ErrPermission
	writable := true
	if !readOnly {
		// A read-only open must not open the file read-write first: that descriptor
		// would be dropped without a Close, and when the garbage collector finalized it
		// the process would lose every lock it holds on the file.
		f, err = os.OpenFile(path, os.O_RDWR, 0)
	}
	if err != nil {
		f, err = os.Open(path)
		writable = false
	}
	if err != nil {
		releasePath(pl, lockKey)
		return nil, err
	}
	pl.ownFile(f)
	// A hot rollback journal belongs to a writer that may still be running, so only the
	// process that holds the exclusive lock may replay it: the C library's rule. A reader
	// waits for the journal to go away instead of undoing a transaction that is being
	// committed (doing that lost committed rows in the multi-process writer test).
	if !readOnly {
		if err := recoverJournalWithLock(path, f); err != nil && !os.IsNotExist(err) {
			fileOwners.Delete(f)
			f.Close()
			releasePath(pl, lockKey)
			return nil, err
		}
	}
	st, err := f.Stat()
	if err != nil {
		fileOwners.Delete(f)
		f.Close()
		releasePath(pl, lockKey)
		return nil, err
	}
	db := &DB{path: path, r: f, closer: f, f: f, writable: writable, size: st.Size(), pathLock: pl, lockKey: lockKey, walAutoCheckpoint: 1000, groupSpillGroups: 100000, cacheSize: -2000, synchronous: 2, journalSizeLimit: -1, lockingMode: "normal", maxPageCount: 1073741823, ftsPostingsDrop: true, checkpointGate: true}
	// A writable WAL handle publishes its wal-index, so a C connection that has the region
	// mapped sees this engine's commits. Read-only handles never write the region.
	db.sharedWAL = writable
	if writable && pl != nil {
		pathLocksMu.Lock()
		pl.writers++
		pl.writerGen++
		gen := pl.writerGen
		pathLocksMu.Unlock()
		db.writerCounted = true
		db.refreshGen = gen
	}
	if err := db.init(); err != nil {
		f.Close()
		releasePath(pl, lockKey)
		return nil, err
	}
	if !readOnly {
		if err := db.recoverAttached2PC(); err != nil {
			f.Close()
			releasePath(pl, lockKey)
			return nil, err
		}
	}
	return db, nil
}

// EnableSharedWAL lets this handle publish the WAL's wal-index on commit, so a C library
// connection that has the region mapped sees the commits. The engine also updates a region the
// C library created whenever it writes the log.
func (db *DB) EnableSharedWAL() {
	db.sharedWAL = true
}

// shmExists reports whether a wal-index file is present, which means a C connection created it
// (or this handle did with SharedWAL).
func (db *DB) shmExists() bool {
	if db.path == "" {
		return false
	}
	_, err := os.Stat(db.path + "-shm")
	return err == nil
}

// OpenReader opens a database image held by an io.ReaderAt. The reader must
// stay valid for the lifetime of the returned DB; path is used in messages.
func OpenReader(r io.ReaderAt, size int64, path string) (*DB, error) {
	db := &DB{path: path, r: r, size: size, cacheSize: -2000, synchronous: 2, journalSizeLimit: -1, lockingMode: "normal", maxPageCount: 1073741823, ftsPostingsDrop: true, checkpointGate: true}
	if err := db.init(); err != nil {
		return nil, err
	}
	return db, nil
}

// OpenBytes opens a database image held in memory.
func OpenBytes(data []byte, path string) (*DB, error) {
	return OpenReader(bytes.NewReader(data), int64(len(data)), path)
}

func (db *DB) init() error {
	if db.size > 0 && db.size < minPageSize {
		return fmt.Errorf("%s: %w (file is %d bytes)", db.path, ErrNotSQLite, db.size)
	}
	// A zero byte file is a database that was created but never written, which
	// SQLite treats as empty. A write-ahead log beside it may hold the whole
	// database, so the page size is only known after the log is read.
	var buf []byte
	pageSize := 0
	if db.size > 0 {
		buf = make([]byte, headerSize)
		if _, err := db.r.ReadAt(buf, 0); err != nil {
			return err
		}
		if string(buf[:magicSize]) != "SQLite format 3\x00" {
			return fmt.Errorf("%s: %w", db.path, ErrNotSQLite)
		}
		pageSize = int(binary.BigEndian.Uint16(buf[16:18]))
		if pageSize == 1 {
			pageSize = maxPageSize
		}
		if pageSize < minPageSize || pageSize > maxPageSize || pageSize&(pageSize-1) != 0 {
			return fmt.Errorf("%s: bad page size %d", db.path, pageSize)
		}
		if db.size%int64(pageSize) != 0 {
			return fmt.Errorf("%s: size %d is not a multiple of page size %d",
				db.path, db.size, pageSize)
		}
	}
	// A write-ahead log beside the file holds commits newer than the main
	// file, including page 1, so the header is read from the log when it has
	// one.
	var w *walLog
	if db.path != "" {
		ww, _, err := readWAL(db.path, pageSize)
		if err != nil {
			return fmt.Errorf("%s: %w", db.path, err)
		}
		w = ww
		if w != nil {
			page1 := make([]byte, w.sz)
			if ok, err := w.readPage(1, page1); err != nil {
				return fmt.Errorf("%s: %w", db.path, err)
			} else if ok && len(page1) >= headerSize &&
				string(page1[:magicSize]) == "SQLite format 3\x00" {
				buf = page1[:headerSize]
				pageSize = w.sz
			}
		}
	}
	var h Header
	var err error
	if buf == nil {
		// Nothing was ever written: SQLite's defaults, an empty schema.
		h = Header{PageSize: defaultPageSize, Encoding: EncUTF8}
	} else {
		h, err = parseHeader(buf)
		if err != nil {
			return fmt.Errorf("%s: %w", db.path, err)
		}
	}
	if pageSize != 0 && h.PageSize != pageSize {
		return fmt.Errorf("%s: inconsistent page sizes %d and %d", db.path, pageSize, h.PageSize)
	}
	db.pageSize = h.PageSize
	db.usable = h.PageSize - h.Reserved
	db.filePages = int(db.size) / h.PageSize
	if w != nil {
		db.wal = w
		db.walCheckpointed = nil
		if int(w.nPage) > db.filePages {
			db.filePages = int(w.nPage)
		}
	}
	db.hdr = h
	db.size = int64(db.filePages) * int64(h.PageSize)
	db.cache = newPageCache(cacheBudget(h.PageSize))
	// The generation store mirrors what a commit publishes, so a reader can pin the
	// pages of the state it started in. Its page budget is the cache's, expressed in
	// pages of this file's size.
	db.gens = newGenStore(cacheBudget(h.PageSize) / h.PageSize)
	if h.PageCount != 0 && int(h.PageCount) > db.filePages {
		return fmt.Errorf("%s: header claims %d pages, file holds %d",
			db.path, h.PageCount, db.filePages)
	}
	db.journalMode = h.JournalMode()
	db.dataVersion = 1
	db.dataVersionSeen = h.FileChangeCounter
	_ = db.RegisterAggregate("sha3_agg", -1, func() UserAggregate { return &sha3AggState{} })
	return nil
}

func parseHeader(b []byte) (Header, error) {
	var h Header
	pageSize := int(binary.BigEndian.Uint16(b[16:18]))
	if pageSize == 1 {
		pageSize = maxPageSize
	}
	if pageSize < minPageSize || pageSize > maxPageSize || pageSize&(pageSize-1) != 0 {
		return h, fmt.Errorf("bad page size %d", pageSize)
	}
	h.PageSize = pageSize
	h.WriteVersion = b[18]
	h.ReadVersion = b[19]
	h.Reserved = int(b[20])
	if pageSize-h.Reserved < 480 {
		return h, fmt.Errorf("reserved space %d leaves %d bytes per page",
			h.Reserved, pageSize-h.Reserved)
	}
	h.MaxPayloadFrac = int(b[21])
	h.MinPayloadFrac = int(b[22])
	h.LeafPayloadFrac = int(b[23])
	h.FileChangeCounter = binary.BigEndian.Uint32(b[24:28])
	h.PageCount = binary.BigEndian.Uint32(b[28:32])
	h.FreelistTrunk = binary.BigEndian.Uint32(b[32:36])
	h.FreelistPages = binary.BigEndian.Uint32(b[36:40])
	h.SchemaCookie = binary.BigEndian.Uint32(b[40:44])
	h.SchemaFormat = binary.BigEndian.Uint32(b[44:48])
	h.DefaultCacheSize = int32(binary.BigEndian.Uint32(b[48:52]))
	h.LargestRootPage = binary.BigEndian.Uint32(b[52:56])
	// A zero encoding means the header was never initialised; SQLite treats
	// that as its default, UTF-8.
	h.Encoding = TextEncoding(binary.BigEndian.Uint32(b[56:60]))
	if h.Encoding == 0 {
		h.Encoding = EncUTF8
	}
	if h.Encoding < EncUTF8 || h.Encoding > EncUTF16BE {
		return h, fmt.Errorf("bad text encoding %d", h.Encoding)
	}
	h.UserVersion = binary.BigEndian.Uint32(b[60:64])
	h.IncrVacuum = binary.BigEndian.Uint32(b[64:68])
	h.ApplicationID = binary.BigEndian.Uint32(b[68:72])
	h.VersionValidFor = binary.BigEndian.Uint32(b[92:96])
	h.SQLiteVersion = binary.BigEndian.Uint32(b[96:100])
	return h, nil
}

const defaultCacheBytes = 32 << 20

func cacheBudget(pageSize int) int {
	n := defaultCacheBytes
	if n < pageSize*16 {
		n = pageSize * 16
	}
	return n
}

// Close rolls back an open transaction, then closes the underlying file and
// any write-ahead log, when the DB owns them.
func (db *DB) Close() error {
	// A transaction holds the lock. Returning ErrBusy is better than blocking
	// forever when a caller defers Close and then leaves a transaction open.
	if !db.mu.TryLock() {
		return ErrBusy
	}
	defer db.mu.Unlock()
	if db.tx != nil {
		db.tx.rollbackNoLock()
	}
	db.sqlTx = nil
	_ = db.rollbackAttached()
	db.closeTemp()
	for _, ad := range db.attached {
		_ = ad.Close()
	}
	for _, p := range db.attachedTemp {
		for _, suffix := range []string{"", "-journal", "-wal", "-shm", "-wal.idx"} {
			_ = os.Remove(p + suffix)
		}
	}
	db.attached = nil
	db.attachedTemp = nil
	db.attachedOrder = nil
	db.cache.clear()
	setHeapLimit(db, math.MaxInt64)
	db.wal.close()
	_ = unmapFile(db.mmapData)
	db.mmapData = nil
	if db.exclusiveHeld {
		if db.f != nil {
			_ = unlockFile(db.f)
		}
		if db.pathLock != nil {
			db.pathLock.mu.Unlock()
		}
		db.exclusiveHeld = false
	}
	var err error
	if db.closer != nil {
		if db.f != nil && db.pathLock != nil {
			err = db.pathLock.closeFile(db.f)
		} else {
			err = db.closer.Close()
		}
	}
	if db.snapRelease != nil {
		db.snapRelease()
		db.snapRelease = nil
	}
	if db.writerCounted && db.pathLock != nil {
		pathLocksMu.Lock()
		db.pathLock.writers--
		db.pathLock.writerGen++
		pathLocksMu.Unlock()
		db.writerCounted = false
	}
	releasePath(db.pathLock, db.lockKey)
	db.pathLock = nil
	return err
}

// Snapshot opens a read-only handle that sees the database as of this call. With a
// write-ahead log a writer may commit while the snapshot is used: the handle keeps
// its own view, and a checkpoint or a VACUUM waits until it is closed. The caller
// must Close the handle.
//
// The snapshot records the size and modification time of the main file and of the
// log, so a checkpoint run by another process, which this process cannot hold off,
// makes reading report ErrSnapshotLost instead of mixing two states.
func (db *DB) Snapshot() (*DB, error) {
	if db.path == "" {
		return nil, fmt.Errorf("%w: a database with no file has no snapshot", ErrUnsupported)
	}
	if db.wal == nil {
		// Without a log a commit rewrites the main file, which no snapshot can
		// survive; use a read transaction on the writer's handle instead.
		return nil, fmt.Errorf("%w: a snapshot needs a write-ahead log", ErrUnsupported)
	}
	if db.pathLock == nil {
		return OpenReadOnly(db.path)
	}
	release := db.pathLock.addSnapshot()
	rd, err := OpenReadOnly(db.path)
	if err != nil {
		release()
		return nil, err
	}
	rd.snapRelease = release
	if st, ok := fileSnapStamp(rd.f); ok {
		rd.snapStamp = &st
	}
	// The pages this handle already has are immutable and describe the same
	// committed state, so share a bounded amount of them.
	warm := snapshotWarmBytes / rd.pageSize
	if warm < 16 {
		warm = 16
	}
	db.cache.copyInto(rd.cache, warm)
	return rd, nil
}

// Path returns the database file name.
func (db *DB) Path() string { return db.path }

// Header returns the parsed header.
func (db *DB) Header() Header { return db.hdr }

// PageSize returns the page size in bytes.
func (db *DB) PageSize() int { return db.pageSize }

// UsableSize returns the page size minus reserved bytes.
func (db *DB) UsableSize() int { return db.usable }

// FilePages returns the page count derived from the file size.
func (db *DB) FilePages() int { return db.filePages }

// snapStamp records the main file's size and modification time when a reader
// snapshot is taken. A checkpoint in another process rewrites the file, and a
// snapshot that then read a page it had not cached would mix two states, so it
// reports ErrSnapshotLost instead.
type snapStamp struct {
	size   int64
	mod    int64
	walSz  int64
	walMod int64
}

func fileSnapStamp(f *os.File) (snapStamp, bool) {
	if f == nil {
		return snapStamp{}, false
	}
	st, err := f.Stat()
	if err != nil {
		return snapStamp{}, false
	}
	out := snapStamp{size: st.Size(), mod: st.ModTime().UnixNano()}
	if ws, err := os.Stat(f.Name() + "-wal"); err == nil {
		out.walSz = ws.Size()
		out.walMod = ws.ModTime().UnixNano()
	}
	return out, true
}

// checkSnapshot reports ErrSnapshotLost once the file behind a reader snapshot has
// been rewritten.
func (db *DB) checkSnapshot() error {
	if db.snapStamp == nil {
		return nil
	}
	now, ok := fileSnapStamp(db.f)
	if !ok {
		return nil
	}
	if now.size != db.snapStamp.size || now.mod != db.snapStamp.mod {
		return ErrSnapshotLost
	}
	// A commit appends to the log, which the snapshot's pinned map already accounts
	// for; a log that shrank was truncated under it.
	if now.walSz < db.snapStamp.walSz {
		return ErrSnapshotLost
	}
	return nil
}

// pageView returns the cached page image. Callers must not modify it.
func (db *DB) pageView(pgno uint32) ([]byte, error) {
	return db.pageViewGen(pgno, nil)
}

// pageViewGen returns the image of a page as of a pinned generation, or the current
// state when gen is nil. A generation holds the pages a commit changed: the image the
// commit overwrote and, in the newer link, the image it wrote. A reader that pinned a
// generation therefore reads the state it started in, including pages it had not read
// before the commit.
func (db *DB) pageViewGen(pgno uint32, gen *pageGen) ([]byte, error) {
	if pgno < 1 || int(pgno) > db.filePages {
		return nil, fmt.Errorf("page %d out of range (file has %d pages)", pgno, db.filePages)
	}
	if gen != nil {
		if p := gen.lookup(pgno); p != nil {
			if err := db.checkCellSizes(pgno, p); err != nil {
				return nil, err
			}
			return p, nil
		}
	}
	if p, ok := db.cache.get(pgno); ok {
		if err := db.checkCellSizes(pgno, p); err != nil {
			return nil, err
		}
		return p, nil
	}
	b := make([]byte, db.pageSize)
	if db.wal != nil {
		// The pinned log holds byte offsets, so a log that another process truncated
		// would serve zeroed pages; the stamp check turns that into an error.
		if err := db.checkSnapshot(); err != nil {
			return nil, err
		}
		// A refresh replaces and closes the log, so the read holds the lock shared
		// (exclusively a statement would deadlock against the refresh that runs
		// before it under the exclusive lock).
		db.refreshMu.RLock()
		wal := db.wal
		var ok bool
		var werr error
		if wal != nil {
			ok, werr = wal.readPage(pgno, b)
		}
		db.refreshMu.RUnlock()
		if err := werr; err != nil {
			return nil, fmt.Errorf("page %d in the write-ahead log: %w", pgno, err)
		} else if ok {
			if err := db.checkCellSizes(pgno, b); err != nil {
				return nil, err
			}
			db.cache.put(pgno, b)
			return b, nil
		}
	}
	// A page that is neither cached nor in the pinned log comes from the main file,
	// which another process's checkpoint may have rewritten.
	if err := db.checkSnapshot(); err != nil {
		return nil, err
	}
	off := int64(pgno-1) * int64(db.pageSize)
	if db.mmapData != nil && off >= 0 && off+int64(db.pageSize) <= int64(len(db.mmapData)) {
		copy(b, db.mmapData[off:off+int64(db.pageSize)])
		if err := db.checkCellSizes(pgno, b); err != nil {
			return nil, err
		}
		db.cache.put(pgno, b)
		return b, nil
	}
	n, err := db.r.ReadAt(b, off)
	if err != nil {
		if err == io.EOF && n == len(b) {
			if err := db.checkCellSizes(pgno, b); err != nil {
				return nil, err
			}
			db.cache.put(pgno, b)
			return b, nil
		}
		return nil, fmt.Errorf("page %d: %w", pgno, err)
	}
	if err := db.checkCellSizes(pgno, b); err != nil {
		return nil, err
	}
	db.cache.put(pgno, b)
	return b, nil
}

// readPage fills buf[:pageSize] with page pgno (1-based).
func (db *DB) readPage(pgno uint32, buf []byte) ([]byte, error) {
	p, err := db.pageView(pgno)
	if err != nil {
		return nil, err
	}
	b := buf[:db.pageSize]
	copy(b, p)
	return b, nil
}

// Page reads one page into a fresh buffer.
func (db *DB) Page(pgno uint32) ([]byte, error) {
	lease1, err := db.readLock()
	if err != nil {
		return nil, err
	}
	defer db.readUnlock(lease1)
	p, err := db.pageView(pgno)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(p))
	copy(out, p)
	return out, nil
}

// readLease is what one readLock call holds. A statement may use the WAL's read mark instead
// of the file lock; the lease records which one it took so readUnlock releases exactly that.
type readLease struct {
	db *DB
	// shm is the read mark held for this lease, nil when the file lock is used.
	shm *shmReadMark
}

func (db *DB) readLock() (*readLease, error) {
	if db.exclusiveHeld {
		return &readLease{db: db}, nil
	}
	// A WAL reader can pin its frames with a read mark in the wal-index instead of taking the
	// whole-file lock, so a writer appending to the log runs at the same time. Anything that does
	// not fit (no region, a stale region, a full mark table) falls back to the file lock.
	if db.wal != nil && db.pathLock != nil && db.path != "" {
		frame := walFrameCount(db.wal, db.pageSize)
		if frame > 0 {
			if mark, err := db.pathLock.acquireSHMRead(db.path, frame); err == nil {
				return &readLease{db: db, shm: mark}, nil
			}
		}
	}
	if err := db.busyRetry(func() error {
		if db.pathLock != nil {
			if !db.pathLock.mu.TryRLock() {
				return ErrLocked
			}
			if err := db.pathLock.acquireFileRead(db.f); err != nil {
				db.pathLock.mu.RUnlock()
				return err
			}
			return nil
		}
		return lockFile(db.f, false)
	}); err != nil {
		return nil, err
	}
	return &readLease{db: db}, nil
}

// walFrameCount is the number of frames in a parsed log.
func walFrameCount(w *walLog, pageSize int) uint32 {
	if w == nil || w.end < 32 {
		return 0
	}
	return uint32((w.end - 32) / int64(24+pageSize))
}

// revalidate checks that the lease's read mark still covers the log the statement will read. A
// refresh can advance the log past the mark; then the lease drops to the file lock, which is safe
// for any log state. It returns an error only when the fallback lock cannot be taken.
func (lease *readLease) revalidate() error {
	if lease == nil || lease.shm == nil {
		return nil
	}
	db := lease.db
	if walFrameCount(db.wal, db.pageSize) == lease.shm.frame {
		return nil
	}
	db.pathLock.releaseSHMRead(lease.shm)
	lease.shm = nil
	return db.busyRetry(func() error {
		if db.pathLock != nil {
			if !db.pathLock.mu.TryRLock() {
				return ErrLocked
			}
			if err := db.pathLock.acquireFileRead(db.f); err != nil {
				db.pathLock.mu.RUnlock()
				return err
			}
			return nil
		}
		return lockFile(db.f, false)
	})
}

func (db *DB) busyRetry(fn func() error) error {
	if db.busyTimeout <= 0 {
		// Without a timeout there is nothing to wait for, so the clock is not read:
		// this runs once per statement.
		return fn()
	}
	timeout := time.Duration(db.busyTimeout) * time.Millisecond
	deadline := time.Now().Add(timeout)
	delay := time.Millisecond
	for {
		err := fn()
		if err == nil {
			return nil
		}
		if !errors.Is(err, ErrLocked) || db.busyTimeout <= 0 || !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(delay)
		if delay < 10*time.Millisecond {
			delay *= 2
		}
	}
}

func (db *DB) readUnlock(lease *readLease) {
	if db.exclusiveHeld || lease == nil {
		return
	}
	if lease.shm != nil {
		if db.pathLock != nil {
			db.pathLock.releaseSHMRead(lease.shm)
		}
		lease.shm = nil
		return
	}
	if db.pathLock != nil {
		db.pathLock.releaseFileRead(db.f)
		db.pathLock.mu.RUnlock()
		return
	}
	if db.f != nil {
		_ = unlockFile(db.f)
	}
}

// localPayloadSize returns how many payload bytes live in the b-tree cell
// itself, per the "cell payload overflow" rules in the file format document.
// table reports a table leaf or interior cell (X = U-35) rather than an
// index cell (X = ((U-12)*64/255)-23).
func (db *DB) localPayloadSize(payload int, table bool) int {
	u := db.usable
	x := ((u-12)*64)/255 - 23
	if table {
		x = u - 35
	}
	m := ((u - 12) * 32 / 255) - 23
	if m < 0 {
		m = 0
	}
	if payload <= x {
		return payload
	}
	k := m + (payload-m)%(u-4)
	if k <= x {
		return k
	}
	return m
}

func (db *DB) checkCellSizes(pgno uint32, p []byte) error {
	if db.cellSizeCheck == 0 {
		return nil
	}
	if len(p) < db.pageSize {
		return corruptf("page %d is short", pgno)
	}
	base := 0
	if pgno == 1 {
		base = 100
	}
	if base+8 > len(p) {
		return corruptf("page %d has no b-tree header", pgno)
	}
	typ := p[base]
	if typ != 2 && typ != 5 && typ != 10 && typ != 13 {
		return nil
	}
	ncell := int(binary.BigEndian.Uint16(p[base+3 : base+5]))
	ptr := base + 8
	if typ == 2 || typ == 5 {
		// An interior page's header is 12 bytes: the right-most child pointer
		// sits before the cell pointer array.
		ptr = base + 12
	}
	if ptr+2*ncell > db.usable {
		return corruptf("page %d cell pointer array overflows", pgno)
	}
	minOff := ptr + 2*ncell
	for i := 0; i < ncell; i++ {
		off := int(binary.BigEndian.Uint16(p[ptr+2*i : ptr+2*i+2]))
		if off < minOff || off >= db.usable {
			return corruptf("page %d cell %d offset %d is outside the cell area", pgno, i, off)
		}
	}
	return nil
}

func (db *DB) setMmapSize(n int64) {
	db.mmapSize = n
	_ = unmapFile(db.mmapData)
	db.mmapData = nil
	if n <= 0 || db.f == nil {
		return
	}
	st, err := db.f.Stat()
	if err != nil || st.Size() <= 0 {
		return
	}
	size := n
	if size > st.Size() {
		size = st.Size()
	}
	b, err := mapFile(db.f, size)
	if err == nil {
		db.mmapData = b
	}
}
