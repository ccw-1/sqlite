package sqlite

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Tx is a write transaction. It holds the database lock from Begin until
// Commit or Rollback, so a DB value has at most one writer and no reader
// running through that same value.
type Tx struct {
	db   *DB
	w    *writeTx
	done bool
	// tables is the schema as it stood when the transaction began, plus every
	// table created in this transaction. The file is not re-read on every
	// insert.
	tables map[string]*Table
	views  map[string]*View
	// blocked names tables with an index or trigger this engine cannot
	// maintain, so writing one would leave the file internally inconsistent.
	blocked map[string]bool
	// nextRow caches the next automatic rowid per table root.
	nextRow  map[uint32]int64
	pathLock *pathLock
	// shmFile is set when the transaction holds the WAL write lock (byte 0 of the -shm)
	// instead of the whole-file write lock. A WAL writer excludes other writers through that
	// byte, while readers use their own read marks and run concurrently. fileShared says the
	// transaction also holds the shared file lock, which keeps a C checkpointer or a closing
	// connection from removing the log under it.
	shmFile    *os.File
	fileShared bool
	// argText is reset for every inserted row and holds the bytes of the text
	// arguments, so binding a string argument copies nothing into a fresh slice.
	// Index keys copy what they keep.
	argText []byte
	// updVals is the value slice an UPDATE builds each row in, reused across the
	// statements of one transaction.
	updVals []Value
	// indexesAll and indexesByTable describe the secondary indexes. A table
	// with a supported index maintains it on insert; a delete or update marks
	// the table dirty and rebuilds its indexes at commit.
	indexesAll        []*Index
	indexesByTable    map[string][]*Index
	dirtyIndexes      map[*Index]*Table
	skipIndex         map[string]bool
	replace           bool
	returningText     string
	retCols           []string
	retRows           [][]Value
	retExprs          []qexpr
	retPrepared       bool
	retTab            *Table
	suppressReturning bool

	triggersAll       []*Trigger
	triggersByTable   map[string][]*Trigger
	activeTriggers    map[string]bool
	triggerDepth      int
	recursiveTriggers bool
	ignoreChecks      bool
	deferAllFK        bool
	savepoints        []sqlSavepoint
	zipBackups        map[string][]byte
	// ftsDirty names the full text tables whose documents this transaction
	// changed; their postings are rebuilt (or marked stale) before the pages
	// are written.
	ftsDirty []ftsDirtyTable
	// Scratch buffers for one statement, so a row does not allocate its value
	// slice, its presence flags and its column targets. A transaction is used by
	// one goroutine at a time.
	insVals    []Value
	insPresent []bool
	insTargets []int
	// rowValBufs gives one value buffer per trigger depth, so an insert does not
	// allocate the row it normalises and a trigger's insert cannot clobber the
	// values the outer statement is still using.
	rowValBufs [][]Value
	// updBufs is a stack of UPDATE match buffers, one per nested statement. A
	// trigger fired by an UPDATE can run another UPDATE, and each level needs its
	// own rows and overflow list.
	updBufs  []updateBuf
	updDepth int
	// updSingle is the scratch row of an UPDATE whose range names one rowid.
	updSingle []Value
	updTS     []joinTable
}

// updateBuf holds the rows matched by one UPDATE statement. It lives on the
// transaction so a prepared point UPDATE reuses the same backing array for
// every execution.
type updateBuf struct {
	rows     []rowMatch
	overflow []int64
	payload  []byte
}

// rowValueBuffer returns n values of scratch for an insert at the given trigger
// depth. Each depth has its own buffer because an insert fired by a trigger runs
// inside the statement that caused it.
func (t *Tx) rowValueBuffer(depth, n int) []Value {
	for len(t.rowValBufs) <= depth {
		t.rowValBufs = append(t.rowValBufs, nil)
	}
	buf := t.rowValBufs[depth]
	if cap(buf) < n {
		buf = make([]Value, n)
	}
	buf = buf[:n]
	t.rowValBufs[depth] = buf
	return buf
}

// updateRowMaterialiseLimit is the number of matched rows an UPDATE keeps with
// their values. Past it only the rowids are kept, so a very large statement does not
// hold one value slice per row.
const updateRowMaterialiseLimit = 20000

// rowMatch is one row matched by an UPDATE.
type rowMatch struct {
	rowid int64
	vals  []Value
}

type writeTx struct {
	serial  uint64
	typeBuf []byte
	bodyBuf []byte
	recBuf  []byte
	// cellArena hands out the bytes of a new cell. A cell lives as long as the
	// transaction, so one arena per transaction replaces an allocation per row.
	cellArena []byte
	// keyArena holds the index keys a page keeps for later comparisons, which
	// must not alias the caller's values.
	keyArena valueArena
	// keyScratch and indexRec are reused for the key and the payload of one
	// index entry; the page cell copies both.
	keyScratch  []Value
	indexRec    []byte
	db          *DB
	pages       map[uint32][]byte
	parsed      map[uint32]*wpPage
	parsedIndex map[uint32]*wpIndexPage
	dirty       map[uint32]bool
	isNew       map[uint32]bool
	original    map[uint32][]byte
	freed       map[uint32]bool
	next        uint32
	startSize   uint32
	hdr         Header
	walMode     bool
	wal         *walWriter
	// lastRowid is the rowid assigned by the most recent Insert.
	lastRowid    int64
	indexRebuild map[*Index]*Table
	// indexMoves counts the entries moved for an index in this transaction, so a
	// bulk update switches to one rebuild instead of moving every entry.
	indexMoves map[*Index]int
	// splitPrefix is the scratch slice the split point search fills.
	splitPrefix []int
	// allocErr records a failure to take a page from the freelist, which the commit
	// reports instead of leaving a corrupt freelist behind.
	allocErr  error
	wrDeleted map[*Table]map[string]bool
	trimTo    uint32
}

// Begin starts a write transaction. It returns ErrBusy when another
// transaction is open and ErrReadOnly when the file was opened read-only.
func (db *DB) Begin() (*Tx, error) {
	db.mu.Lock()
	if db.tx != nil {
		db.mu.Unlock()
		return nil, ErrBusy
	}
	if !db.writable || db.f == nil {
		db.mu.Unlock()
		return nil, ErrReadOnly
	}
	var pl *pathLock
	var shmFile *os.File
	shmFileShared := false
	if !db.exclusiveHeld {
		if db.pathLock != nil {
			if err := db.busyRetry(func() error {
				if !db.pathLock.mu.TryLock() {
					return ErrLocked
				}
				return nil
			}); err != nil {
				db.mu.Unlock()
				return nil, err
			}
			pl = db.pathLock
		}
		// A WAL writer excludes other writers through the wal-index write lock, which leaves
		// readers free. Without a region, or before a WAL exists, the whole-file lock is still
		// the answer.
		if db.wal != nil && db.pathLock != nil && (db.sharedWAL || db.shmExists()) {
			f, err := db.pathLock.acquireSHMFile(db.path, db.sharedWAL)
			if err != nil {
				if pl != nil {
					pl.mu.Unlock()
				}
				db.mu.Unlock()
				return nil, err
			}
			// The shared file lock keeps a C checkpointer or a closing connection from
			// removing the log under the transaction. The shm write lock is what excludes
			// another writer, and it does not exclude readers.
			if err := db.busyRetry(func() error { return lockFileSharedWAL(db.f) }); err != nil {
				db.pathLock.releaseSHMFile()
				if pl != nil {
					pl.mu.Unlock()
				}
				db.mu.Unlock()
				return nil, err
			}
			if lerr := db.busyRetry(func() error { return lockSHMByte(f, 0, true) }); lerr != nil {
				_ = unlockFileSharedWAL(db.f)
				db.pathLock.releaseSHMFile()
				if pl != nil {
					pl.mu.Unlock()
				}
				db.mu.Unlock()
				return nil, lerr
			}
			shmFile = f
		}
		if shmFile == nil {
			if err := db.busyRetry(func() error { return lockFile(db.f, true) }); err != nil {
				if pl != nil {
					pl.mu.Unlock()
				}
				db.mu.Unlock()
				return nil, err
			}
		} else {
			shmFileShared = true
		}
	}
	fail := func(err error) (*Tx, error) {
		if !db.exclusiveHeld {
			if shmFile != nil {
				_ = unlockSHMByte(shmFile, 0)
				db.pathLock.releaseSHMFile()
			}
			if shmFileShared {
				_ = unlockFileSharedWAL(db.f)
			} else {
				unlockFile(db.f)
			}
			if pl != nil {
				pl.mu.Unlock()
			}
		}
		db.mu.Unlock()
		return nil, err
	}
	skipRefresh := db.skipHeaderRefresh
	db.skipHeaderRefresh = false
	if !skipRefresh {
		stale := !db.stampUnchanged()
		// A write transaction always re-reads the header and the log: another process may
		// have committed since the stamp was taken, and a coarse file timestamp cannot be
		// trusted to notice (the multi-process writer test lost rows when this shortcut
		// was used).
		if err := db.refreshForWriteForce(); err != nil {
			return fail(err)
		}
		if traceWriter {
			var hb [28]byte
			fileCtr := uint32(0)
			if _, err := db.f.ReadAt(hb[:], 0); err == nil {
				fileCtr = binary.BigEndian.Uint32(hb[24:28])
			}
			fmt.Fprintf(os.Stderr, "BEGIN pid=%d stale=%v ctr=%d fileCtr=%d pages=%d\n", os.Getpid(), stale, db.hdr.FileChangeCounter, fileCtr, db.filePages)
		}
	}
	walMode := db.wal != nil || db.hdr.WriteVersion == 2 || db.hdr.ReadVersion == 2
	tables, err := db.tables()
	if err != nil {
		return fail(err)
	}
	byName := make(map[string]*Table, len(tables))
	for _, t := range tables {
		byName[foldName(t.Name)] = t
	}
	blocked := make(map[string]bool)
	indexes, err := db.indexes()
	if err != nil {
		return fail(err)
	}
	indexesByTable := make(map[string][]*Index)
	for _, idx := range indexes {
		if !idx.Supported {
			blocked[foldName(idx.TblName)] = true
			continue
		}
		tab := byName[foldName(idx.Table)]
		if tab == nil {
			blocked[foldName(idx.TblName)] = true
			continue
		}
		if err := idx.resolve(tab); err != nil {
			blocked[foldName(idx.TblName)] = true
			continue
		}
		indexesByTable[foldName(tab.Name)] = append(indexesByTable[foldName(tab.Name)], idx)
	}
	viewsList, err := db.views()
	if err != nil {
		return fail(err)
	}
	views := make(map[string]*View, len(viewsList))
	for _, v := range viewsList {
		views[foldName(v.Name)] = v
	}
	triggers, err := db.triggers()
	if err != nil {
		return fail(err)
	}
	triggersByTable := make(map[string][]*Trigger)
	for _, tr := range triggers {
		if !tr.Supported {
			blocked[foldName(tr.TblName)] = true
			continue
		}
		tab := byName[foldName(tr.Table)]
		if tab != nil {
			triggersByTable[foldName(tab.Name)] = append(triggersByTable[foldName(tab.Name)], tr)
			continue
		}
		if v := views[foldName(tr.Table)]; v != nil && tr.Timing == "INSTEAD OF" {
			triggersByTable[foldName(v.Name)] = append(triggersByTable[foldName(v.Name)], tr)
			continue
		}
		blocked[foldName(tr.TblName)] = true
	}
	start := int(db.hdr.PageCount)
	if start == 0 {
		start = db.filePages
	}
	var ww *walWriter
	if walMode {
		ww, err = newWALWriter(db)
		if err != nil {
			return fail(err)
		}
	}
	w := &writeTx{
		db:           db,
		pages:        make(map[uint32][]byte),
		parsed:       make(map[uint32]*wpPage),
		parsedIndex:  make(map[uint32]*wpIndexPage),
		dirty:        make(map[uint32]bool),
		isNew:        make(map[uint32]bool),
		original:     make(map[uint32][]byte),
		freed:        make(map[uint32]bool),
		next:         uint32(start + 1),
		startSize:    uint32(start),
		hdr:          db.hdr,
		walMode:      walMode,
		wal:          ww,
		indexRebuild: make(map[*Index]*Table),
		indexMoves:   make(map[*Index]int),
		wrDeleted:    make(map[*Table]map[string]bool),
	}
	tx := &Tx{
		db:                db,
		w:                 w,
		tables:            byName,
		views:             views,
		blocked:           blocked,
		nextRow:           make(map[uint32]int64),
		indexesAll:        indexes,
		indexesByTable:    indexesByTable,
		dirtyIndexes:      make(map[*Index]*Table),
		skipIndex:         make(map[string]bool),
		triggersAll:       triggers,
		triggersByTable:   triggersByTable,
		activeTriggers:    make(map[string]bool),
		recursiveTriggers: db.recursiveTriggers,
		ignoreChecks:      db.pragmaIntValue("ignore_check_constraints") != 0,
		deferAllFK:        db.pragmaIntValue("defer_foreign_keys") != 0,
		pathLock:          pl,
		shmFile:           shmFile,
		fileShared:        shmFileShared,
	}
	db.tx = tx
	return tx, nil
}

// Commit writes the transaction with a rollback journal and releases the lock.
func (t *Tx) Commit() error {
	if t.done {
		return ErrDone
	}
	defer t.db.invalidateSchema()
	zipOK := false
	defer func() {
		if !zipOK {
			t.restoreZipBackups()
		}
	}()
	if err := t.ftsFlushIndex(); err != nil {
		t.w.rollback()
		t.releaseLock()
		t.db.tx = nil
		t.db.mu.Unlock()
		return err
	}
	t.done = true
	if err := t.rebuildPendingIndexes(); err != nil {
		t.w.rollback()
		t.releaseLock()
		t.db.tx = nil
		t.db.mu.Unlock()
		return err
	}
	if err := t.rebuildDirtyIndexes(); err != nil {
		t.w.rollback()
		t.releaseLock()
		t.db.tx = nil
		t.db.mu.Unlock()
		return err
	}
	if err := t.checkDeferredForeignKeys(); err != nil {
		t.w.rollback()
		t.releaseLock()
		t.db.tx = nil
		t.db.mu.Unlock()
		return err
	}
	err := t.w.commit()
	if err == nil && t.w.walMode && (t.db.sharedWAL || t.db.shmExists()) {
		// A C connection holding the region does not re-read the log on every transaction, so
		// the new frames are published into its wal-index.
		if t.shmFile != nil {
			t.db.publishWALIndexToFile(t.shmFile)
		} else {
			t.db.publishWALIndex()
		}
	}
	if err == nil && t.w.walMode && t.db.walAutoCheckpoint > 0 && t.db.wal != nil {
		if walFrames(t.db.wal) >= t.db.walAutoCheckpoint {
			// The whole-file lock does not exclude a C reader, so the checkpoint has to take
			// the shm locks too. A busy region skips this automatic checkpoint; the next commit
			// or an explicit one tries again.
			if releaseSHM, serr := lockSHMForCheckpointTx(t); serr == nil {
				_ = t.db.checkpointNoLock()
				releaseSHM()
			}
		}
	}
	t.releaseLock()
	t.db.tx = nil
	if t.db.sqlTx == t {
		t.db.sqlTx = nil
	}
	t.totalResetDeferFK()
	t.db.mu.Unlock()
	if err != nil {
		return err
	}
	zipOK = true
	t.zipBackups = nil
	return nil
}

func (t *Tx) rebuildPendingIndexes() error {
	var pks, secondaries [][2]interface{}
	for idx, tab := range t.w.indexRebuild {
		if tab.WithoutRowid && idx.RootPage == tab.RootPage {
			pks = append(pks, [2]interface{}{idx, tab})
		} else {
			secondaries = append(secondaries, [2]interface{}{idx, tab})
		}
	}
	for _, p := range append(pks, secondaries...) {
		if err := t.w.rebuildIndex(p[0].(*Index), p[1].(*Table)); err != nil {
			return err
		}
	}
	return nil
}

func (t *Tx) rebuildDirtyIndexes() error {
	for idx, tab := range t.dirtyIndexes {
		if err := t.w.rebuildIndex(idx, tab); err != nil {
			return err
		}
	}
	return nil
}

// Rollback discards the transaction and releases the lock.
func (t *Tx) Rollback() error {
	if t.done {
		return ErrDone
	}
	defer t.db.invalidateSchema()
	t.done = true
	t.rollbackNoLock()
	t.releaseLock()
	t.db.tx = nil
	if t.db.sqlTx == t {
		t.db.sqlTx = nil
	}
	t.totalResetDeferFK()
	t.db.mu.Unlock()
	return nil
}

func (t *Tx) releaseLock() {
	if t.db != nil && t.db.f != nil && !t.db.exclusiveHeld {
		if t.shmFile != nil {
			_ = unlockSHMByte(t.shmFile, 0)
			if t.db.pathLock != nil {
				t.db.pathLock.releaseSHMFile()
			}
			t.shmFile = nil
		}
		if t.fileShared {
			_ = unlockFileSharedWAL(t.db.f)
		} else {
			_ = unlockFile(t.db.f)
		}
	}
	if t.pathLock != nil {
		t.pathLock.mu.Unlock()
		t.pathLock = nil
	}
}

// rollbackNoLock is used by Close, which already holds the database lock.
func (t *Tx) rollbackNoLock() {
	t.done = true
	t.w.rollback()
	t.restoreZipBackups()
	t.zipBackups = nil
}

func cloneZipBackups(in map[string][]byte) map[string][]byte {
	if in == nil {
		return nil
	}
	out := make(map[string][]byte, len(in))
	for k, v := range in {
		out[k] = append([]byte(nil), v...)
	}
	return out
}

func (t *Tx) backupZipfile(tab *Table) error {
	path, err := zipPathFromArgs(tab.ModuleArgs)
	if err != nil {
		return err
	}
	if t.zipBackups == nil {
		t.zipBackups = make(map[string][]byte)
	}
	if _, ok := t.zipBackups[path]; ok {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	t.zipBackups[path] = data
	return nil
}

func (t *Tx) restoreZipBackups() {
	for path, data := range t.zipBackups {
		if err := os.WriteFile(path, data, 0o644); err != nil {
			continue
		}
		for _, suffix := range []string{"-journal", "-wal", "-shm", "-wal.idx"} {
			_ = os.Remove(path + suffix)
		}
	}
}

func (t *Tx) restoreZipBackupsSnapshot(snap map[string][]byte) {
	for path, data := range t.zipBackups {
		if _, ok := snap[path]; !ok {
			_ = os.WriteFile(path, data, 0o644)
		}
	}
	for path, data := range snap {
		_ = os.WriteFile(path, data, 0o644)
	}
	t.zipBackups = cloneZipBackups(snap)
}

// LastInsertRowid returns the rowid assigned by the most recent Insert in this
// transaction, or 0 when no row has been inserted.
func (t *Tx) LastInsertRowid() int64 { return t.w.lastRowid }

// CreateTable executes CREATE TABLE for a plain rowid table. WITHOUT ROWID,
// STRICT, generated columns, AUTOINCREMENT and constraints that this engine does
// not enforce are refused.
func (t *Tx) CreateTable(sql string) (*Table, error) {
	if t.done {
		return nil, ErrDone
	}
	return t.createTable(sql)
}

// Insert adds one row to a table and returns its rowid. Values are in
// declaration order. An INTEGER PRIMARY KEY column takes its value from the
// corresponding value when it is an integer, and its record slot is left NULL.
// A rowid of zero in that column (or a short value list) asks for the next
// rowid.
func (t *Tx) Insert(table string, values ...Value) (int64, error) {
	if t.done {
		return 0, ErrDone
	}
	return t.insert(table, 0, values, false)
}

// InsertRowid adds one row with an explicit rowid.
func (t *Tx) InsertRowid(table string, rowid int64, values ...Value) error {
	if t.done {
		return ErrDone
	}
	_, err := t.insert(table, rowid, values, true)
	return err
}

// CreateTable creates a table in its own transaction.
func (db *DB) CreateTable(sql string) (*Table, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	tab, err := tx.CreateTable(sql)
	if err != nil {
		tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return tab, nil
}

// Insert adds a row in its own transaction.
func (db *DB) Insert(table string, values ...Value) (int64, error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	id, err := tx.Insert(table, values...)
	if err != nil {
		tx.Rollback()
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

// ---------------------------------------------------------------------------
// write transaction internals

func (w *writeTx) page(pgno uint32) ([]byte, error) {
	if q, ok := w.parsed[pgno]; ok && q.storePending {
		// The parsed page holds newer cells than the buffer, so the words are
		// rebuilt before anyone reads them.
		if err := w.storePage(q); err != nil {
			return nil, err
		}
	}
	if p, ok := w.pages[pgno]; ok {
		return p, nil
	}
	if pgno < 1 || int(pgno) > w.db.filePages {
		return nil, fmt.Errorf("page %d outside a %d page file", pgno, w.db.filePages)
	}
	p, err := w.db.pageView(pgno)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(p))
	copy(out, p)
	w.pages[pgno] = out
	return out, nil
}

func (w *writeTx) mutate(pgno uint32) ([]byte, error) {
	p, err := w.page(pgno)
	if err != nil {
		return nil, err
	}
	if !w.isNew[pgno] && w.original[pgno] == nil {
		w.original[pgno] = append([]byte(nil), p...)
	}
	w.dirty[pgno] = true
	return p, nil
}

func (w *writeTx) alloc() (uint32, []byte) {
	if w.allocErr != nil {
		// A failed earlier allocation already decided this transaction's fate; the
		// caller still needs a page, and the commit reports the error.
		pgno := w.next
		w.next++
		p := make([]byte, w.db.pageSize)
		w.pages[pgno] = p
		w.isNew[pgno] = true
		w.dirty[pgno] = true
		return pgno, p
	}
	if w.hdr.FreelistTrunk != 0 {
		if pgno, p, ok := w.allocFromFreelist(); ok {
			return pgno, p
		}
	}
	pgno := w.next
	w.next++
	p := make([]byte, w.db.pageSize)
	w.pages[pgno] = p
	w.isNew[pgno] = true
	w.dirty[pgno] = true
	return pgno, p
}

// allocFromFreelist takes one page from SQLite's freelist. The last leaf of
// the first trunk is used first; when a trunk has no leaves, the trunk itself
// becomes the allocated page and the next trunk becomes first.
func (w *writeTx) allocFromFreelist() (uint32, []byte, bool) {
	trunk := w.hdr.FreelistTrunk
	page, err := w.page(trunk)
	if err != nil {
		// The header names a trunk that cannot be read: the transaction must fail
		// instead of appending pages and leaving the corrupt freelist in place.
		w.allocErr = fmt.Errorf("%w: freelist page %d: %v", ErrCorrupt, trunk, err)
		return 0, nil, false
	}
	next := binary.BigEndian.Uint32(page[0:4])
	count := binary.BigEndian.Uint32(page[4:8])
	capacity := uint32(w.db.usable/4 - 2)
	if count > capacity {
		w.allocErr = fmt.Errorf("%w: freelist page %d holds %d entries, at most %d fit",
			ErrCorrupt, trunk, count, capacity)
		return 0, nil, false
	}
	var pgno uint32
	if count == 0 {
		pgno = trunk
		w.hdr.FreelistTrunk = next
	} else {
		pgno = binary.BigEndian.Uint32(page[8+4*(count-1):])
		p, err := w.mutate(trunk)
		if err != nil {
			return 0, nil, false
		}
		binary.BigEndian.PutUint32(p[4:8], count-1)
	}
	if w.hdr.FreelistPages > 0 {
		w.hdr.FreelistPages--
	}
	out, err := w.mutate(pgno)
	if err != nil {
		return 0, nil, false
	}
	for i := range out {
		out[i] = 0
	}
	w.isNew[pgno] = false
	delete(w.freed, pgno)
	delete(w.parsed, pgno)
	return pgno, out, true
}

// freePage puts a page on the freelist. Page 1 and the root of a table are
// never passed here. A freed page becomes a trunk when the first trunk has no
// room for another leaf.
func (w *writeTx) freePage(pgno uint32) error {
	if pgno <= 1 || w.freed[pgno] {
		return nil
	}
	capacity := uint32(w.db.usable/4 - 2)
	if w.hdr.FreelistTrunk != 0 {
		page, err := w.page(w.hdr.FreelistTrunk)
		if err != nil {
			return err
		}
		count := binary.BigEndian.Uint32(page[4:8])
		if count < capacity {
			p, err := w.mutate(w.hdr.FreelistTrunk)
			if err != nil {
				return err
			}
			binary.BigEndian.PutUint32(p[8+4*count:], pgno)
			binary.BigEndian.PutUint32(p[4:8], count+1)
			w.hdr.FreelistPages++
			w.freed[pgno] = true
			delete(w.parsed, pgno)
			delete(w.parsedIndex, pgno)
			if w.db.secureDelete != 0 {
				return w.zeroPage(pgno)
			}
			return nil
		}
	}
	// This page becomes a new trunk.
	p, err := w.mutate(pgno)
	if err != nil {
		return err
	}
	if w.db.secureDelete != 0 {
		for i := range p {
			p[i] = 0
		}
	}
	binary.BigEndian.PutUint32(p[0:4], w.hdr.FreelistTrunk)
	binary.BigEndian.PutUint32(p[4:8], 0)
	w.hdr.FreelistTrunk = pgno
	w.hdr.FreelistPages++
	w.freed[pgno] = true
	delete(w.parsed, pgno)
	delete(w.parsedIndex, pgno)
	return nil
}

func (w *writeTx) zeroPage(pgno uint32) error {
	p, err := w.mutate(pgno)
	if err != nil {
		return err
	}
	for i := range p {
		p[i] = 0
	}
	return nil
}

func (w *writeTx) allocLeafTable() uint32 {
	pgno, p := w.alloc()
	p[0] = byte(pageLeafTable)
	binary.BigEndian.PutUint16(p[5:7], uint16(w.db.usable))
	return pgno
}

var traceWriter = os.Getenv("SQLITE_TRACE_WRITER") != ""

func (w *writeTx) commit() error {
	// A transaction that only read has nothing to journal.
	if len(w.dirty) == 0 {
		if w.wal != nil {
			w.wal.close()
		}
		return nil
	}
	// Every page whose cells changed gets its buffer rebuilt once, here, before
	// the journal and the file write read those buffers.
	if err := w.flushPendingStores(); err != nil {
		return w.fail(err)
	}
	// A reader that pinned the current generation must keep seeing the state it
	// started in, so the images this commit overwrites are recorded in that generation
	// before the file (or the log) takes the new ones.
	w.db.gens.keepPreImages(w.original)
	if !w.walMode {
		if err := w.trimFreeTail(); err != nil {
			return w.fail(err)
		}
	}
	if w.next > 0 && w.next-1 > w.db.maxPageCount {
		return w.fail(ErrFull)
	}
	p1, err := w.mutate(1)
	if err != nil {
		return w.fail(err)
	}
	w.hdr.FileChangeCounter++
	w.hdr.VersionValidFor = w.hdr.FileChangeCounter
	w.hdr.PageCount = w.next - 1
	w.hdr.SQLiteVersion = sqliteVersionNumber
	if w.walMode {
		w.hdr.WriteVersion = 2
		w.hdr.ReadVersion = 2
	}
	encodeHeader(p1, w.hdr)
	if w.walMode {
		return w.commitWAL()
	}

	records := make([]journalRecord, 0, len(w.original))
	for pgno, p := range w.original {
		records = append(records, journalRecord{pgno: pgno, page: p})
	}
	sort.Slice(records, func(i, j int) bool { return records[i].pgno < records[j].pgno })
	journalMode := w.db.journalMode
	if journalMode == "" {
		journalMode = w.db.hdr.JournalMode()
	}
	if strings.ToLower(journalMode) != "memory" {
		if traceWriter {
			fmt.Fprintf(os.Stderr, "COMMIT pid=%d ctr=%d pages=%d journal=%d dirty=%d\n", os.Getpid(), w.hdr.FileChangeCounter, w.hdr.PageCount, len(records), len(w.dirty))
		}
		if err := writeJournal(w.db.path, w.db.pageSize, int64(w.startSize), records, w.db.synchronous != 0); err != nil {
			return w.fail(err)
		}
	}
	for pgno := range w.dirty {
		if w.trimTo > 0 && pgno > w.trimTo {
			continue
		}
		p := w.pages[pgno]
		if p == nil {
			continue
		}
		if _, err := w.db.f.WriteAt(p, (int64(pgno)-1)*int64(w.db.pageSize)); err != nil {
			return w.fail(err)
		}
	}
	if w.trimTo > 0 {
		if err := w.db.f.Truncate(int64(w.trimTo) * int64(w.db.pageSize)); err != nil {
			return w.fail(err)
		}
	}
	if w.db.synchronous != 0 {
		if err := w.db.f.Sync(); err != nil {
			return w.fail(err)
		}
	}
	// A journal that is created but whose directory entry is not durable is as bad as
	// one that is removed without being durable: the recovery decision would depend on
	// a directory entry that may appear or vanish after a crash. The directory is
	// synced at synchronous=EXTRA only, because it costs a second flush per commit.
	if w.db.synchronous >= 3 && strings.EqualFold(journalMode, "delete") {
		if err := syncDir(filepath.Dir(w.db.path)); err != nil {
			return err
		}
	}
	if err := finishJournal(w.db.path, journalMode, w.db.journalSizeLimit); err != nil {
		return w.fail(err)
	}
	// The removal must be durable too, or recovery could roll back a committed
	// transaction after a crash; see the note above for why this is EXTRA only.
	if w.db.synchronous >= 3 && strings.EqualFold(journalMode, "delete") {
		if err := syncDir(filepath.Dir(w.db.path)); err != nil {
			return w.fail(err)
		}
	}
	w.db.hdr = w.hdr
	w.db.dataVersionSeen = w.hdr.FileChangeCounter
	w.db.filePages = int(w.hdr.PageCount)
	w.db.size = int64(w.db.filePages) * int64(w.db.pageSize)
	w.db.refreshCacheAfterCommit(w)
	if traceWriter {
		var hb [28]byte
		fileCtr := uint32(0)
		if _, err := w.db.f.ReadAt(hb[:], 0); err == nil {
			fileCtr = binary.BigEndian.Uint32(hb[24:28])
		}
		note := ""
		if fileCtr < w.hdr.FileChangeCounter {
			note = " CLOBBERED"
		}
		fmt.Fprintf(os.Stderr, "AFTER pid=%d ctr=%d fileCtr=%d%s\n", os.Getpid(), w.hdr.FileChangeCounter, fileCtr, note)
	}
	return nil
}

// refreshCacheAfterCommit tells the read cache what this transaction left
// behind. Clearing it made the next statement read every page back from the
// file again, which is a pread per page; instead the pages the transaction
// wrote are published and the pages that no longer exist are dropped.
func (db *DB) refreshCacheAfterCommit(w *writeTx) {
	published := make(map[uint32][]byte, len(w.dirty))
	defer func() {
		// The cache and the generation store hold the same images, so a reader that
		// pins now sees this commit and one pinned before it keeps what the commit
		// overwrote (gens.keepPreImages recorded those before the write).
		db.gens.publish(published)
	}()
	if db.cache == nil {
		return
	}
	for pgno, p := range w.pages {
		if p == nil || int(pgno) > db.filePages {
			continue
		}
		if w.trimTo > 0 && pgno > w.trimTo {
			continue
		}
		if _, ok := w.dirty[pgno]; !ok {
			continue
		}
		// The cache keeps immutable images, so the writer's buffer is copied:
		// a later transaction may write into it.
		img := make([]byte, len(p))
		copy(img, p)
		db.cache.set(pgno, img)
		published[pgno] = img
	}
	db.cache.dropAbove(uint32(db.filePages))
}

// trimFreeTail drops free pages at the end of the file. The freelist is
// rebuilt without them so no trunk points past the new page count.
func (w *writeTx) trimFreeTail() error {
	free, err := w.freePages()
	if err != nil {
		return err
	}
	last := w.next - 1
	trimmed := false
	for last > 1 && free[last] {
		delete(free, last)
		last--
		trimmed = true
	}
	if !trimmed {
		return nil
	}
	w.hdr.FreelistTrunk = 0
	w.hdr.FreelistPages = 0
	w.freed = make(map[uint32]bool)
	for pgno := range free {
		if pgno > last {
			continue
		}
		if err := w.freePage(pgno); err != nil {
			return err
		}
	}
	w.next = last + 1
	w.trimTo = last
	return nil
}

func (w *writeTx) freePages() (map[uint32]bool, error) {
	out := make(map[uint32]bool)
	trunk := w.hdr.FreelistTrunk
	seen := make(map[uint32]bool)
	capacity := uint32(w.db.usable/4 - 2)
	for trunk != 0 {
		if seen[trunk] {
			return nil, corruptf("freelist trunk cycle at page %d", trunk)
		}
		seen[trunk] = true
		out[trunk] = true
		page, err := w.page(trunk)
		if err != nil {
			return nil, err
		}
		next := binary.BigEndian.Uint32(page[0:4])
		count := binary.BigEndian.Uint32(page[4:8])
		if count > capacity {
			return nil, corruptf("freelist trunk %d has %d entries", trunk, count)
		}
		for i := uint32(0); i < count; i++ {
			out[binary.BigEndian.Uint32(page[8+4*i:])] = true
		}
		trunk = next
	}
	return out, nil
}

func (w *writeTx) commitWAL() error {
	if w.wal == nil {
		return fmt.Errorf("%w: no WAL writer", ErrCorrupt)
	}
	dirtyPages := make(map[uint32][]byte, len(w.dirty))
	for pgno := range w.dirty {
		dirtyPages[pgno] = w.pages[pgno]
	}
	if err := w.wal.append(dirtyPages, w.hdr.PageCount); err != nil {
		return w.failWAL(err)
	}
	w.wal.close()
	if err := refreshWAL(w.db); err != nil {
		return err
	}
	w.db.hdr = w.hdr
	w.db.dataVersionSeen = w.hdr.FileChangeCounter
	w.db.filePages = int(w.hdr.PageCount)
	w.db.size = int64(w.db.filePages) * int64(w.db.pageSize)
	w.db.refreshCacheAfterCommit(w)
	if traceWriter {
		var hb [28]byte
		fileCtr := uint32(0)
		if _, err := w.db.f.ReadAt(hb[:], 0); err == nil {
			fileCtr = binary.BigEndian.Uint32(hb[24:28])
		}
		note := ""
		if fileCtr < w.hdr.FileChangeCounter {
			note = " CLOBBERED"
		}
		fmt.Fprintf(os.Stderr, "AFTER pid=%d ctr=%d fileCtr=%d%s\n", os.Getpid(), w.hdr.FileChangeCounter, fileCtr, note)
	}
	return nil
}

func (w *writeTx) failWAL(cause error) error {
	if w.wal != nil {
		_ = w.wal.truncateStart()
		w.wal.close()
	}
	w.db.cache.clear()
	return cause
}

// fail restores the pages named by the journal, then returns the original
// error. A restoration error is joined so a caller sees both.
func (w *writeTx) fail(cause error) error {
	if err := w.restore(); err != nil {
		return fmt.Errorf("%v; rollback failed: %w", cause, err)
	}
	return cause
}

func (w *writeTx) rollback() { _ = w.restore() }

func (w *writeTx) restore() error {
	if w.walMode {
		if w.wal != nil {
			_ = w.wal.truncateStart()
			w.wal.close()
		}
		w.db.cache.clear()
		return nil
	}
	for pgno, p := range w.original {
		if _, err := w.db.f.WriteAt(p, (int64(pgno)-1)*int64(w.db.pageSize)); err != nil {
			return err
		}
	}
	if err := w.db.f.Truncate(int64(w.startSize) * int64(w.db.pageSize)); err != nil {
		return err
	}
	if err := w.db.f.Sync(); err != nil {
		return err
	}
	if err := os.Remove(w.db.path + "-journal"); err != nil && !os.IsNotExist(err) {
		return err
	}
	w.db.hdr.PageCount = w.startSize
	w.db.filePages = int(w.startSize)
	w.db.size = int64(w.startSize) * int64(w.db.pageSize)
	w.db.cache.clear()
	return nil
}

// ---------------------------------------------------------------------------
// table pages

type wpPage struct {
	pgno    uint32
	hdrOff  int
	typ     pageType
	cells   []wpCell
	right   uint32
	used    int  // sum of len(cell.raw), kept current for fits
	tracked bool // used is current for this page
	// storePending marks a page whose cells changed and whose buffer has not been
	// rebuilt yet. A statement that updates many rows of one page then rewrites it
	// once, when the bytes are needed or at commit, instead of once per row.
	storePending bool
	// stored marks a page whose buffer already holds the layout of its cells:
	// storedCells cells, storedUsed bytes, laid out from usable downwards. An
	// append then only writes the new cell and its pointer.
	stored      bool
	storedCells int
	storedUsed  int
	// serial identifies the buffer the page is laid out in. A cell carries the
	// serial it was written with, so a page copied into a new buffer does not
	// skip the cells whose offset happens to match again.
	serial uint64
}

type wpCell struct {
	raw  []byte
	key  int64
	left uint32
	// off is where raw currently sits in the page buffer, serial says which
	// buffer that was, and dirty marks a cell whose bytes changed. storePage
	// lays cells out from the end of the page, so appending a cell leaves every
	// existing offset alone and only new or changed cells are copied.
	off    int
	serial uint64
	dirty  bool
}

type splitResult struct {
	leftMax  int64
	right    uint32
	rootDone bool
}

// loadCellBytes copies src into the arena and returns the new slice, growing the
// arena geometrically so a page's cells share one allocation.
func loadCellBytes(arena, src []byte) ([]byte, []byte) {
	n := len(src)
	if need := len(arena) + n; cap(arena) < need {
		grown := make([]byte, len(arena), need+need/2+64)
		copy(grown, arena)
		arena = grown
	}
	start := len(arena)
	arena = arena[:start+n]
	copy(arena[start:], src)
	return arena[start : start+n : start+n], arena
}

// nextSerial hands out an identity for a page buffer layout.
func (w *writeTx) nextSerial() uint64 {
	w.serial++
	return w.serial
}

func (w *writeTx) loadPage(pgno uint32) (*wpPage, error) {
	if p, ok := w.parsed[pgno]; ok {
		return p, nil
	}
	buf, err := w.page(pgno)
	if err != nil {
		return nil, err
	}
	ho := 0
	if pgno == 1 {
		ho = headerSize
	}
	if len(buf) < ho+8 {
		return nil, corruptf("page %d: short b-tree page", pgno)
	}
	p := &wpPage{pgno: pgno, hdrOff: ho, typ: pageType(buf[ho]), serial: w.nextSerial()}
	if p.typ != pageLeafTable && p.typ != pageInteriorTable {
		return nil, fmt.Errorf("%w: page %d is a %s page", ErrUnsupported, pgno, p.typ)
	}
	n := int(binary.BigEndian.Uint16(buf[ho+3 : ho+5]))
	cellBase := ho + 8
	if p.typ == pageInteriorTable {
		p.right = binary.BigEndian.Uint32(buf[ho+8 : ho+12])
		cellBase += 4
	}
	if cellBase+2*n > len(buf) {
		return nil, corruptf("page %d: cell array does not fit", pgno)
	}
	p.cells = make([]wpCell, 0, n)
	// The cell bytes are copied into one arena rather than one allocation per
	// cell, which matters for a statement that loads a page with a hundred cells.
	var arena []byte
	for i := 0; i < n; i++ {
		off := int(binary.BigEndian.Uint16(buf[cellBase+2*i:]))
		if off < cellBase+2*n || off >= len(buf) {
			return nil, corruptf("page %d: cell %d offset %d", pgno, i, off)
		}
		c := wpCell{off: off, serial: p.serial}
		if p.typ == pageInteriorTable {
			if off+4 > len(buf) {
				return nil, corruptf("page %d: truncated interior cell", pgno)
			}
			c.left = binary.BigEndian.Uint32(buf[off:])
			k, n, ok := decodeVarint(buf[off+4:])
			if !ok {
				return nil, corruptf("page %d: bad interior key", pgno)
			}
			c.key = int64(k)
			c.raw, arena = loadCellBytes(arena, buf[off:off+4+n])
		} else {
			plen, n1, ok := decodeVarint(buf[off:])
			if !ok {
				return nil, corruptf("page %d: bad payload length", pgno)
			}
			k, n2, ok := decodeVarint(buf[off+n1:])
			if !ok {
				return nil, corruptf("page %d: bad rowid", pgno)
			}
			local := w.db.localPayloadSize(int(plen), true)
			total := n1 + n2 + local
			if local < int(plen) {
				total += 4
			}
			if off+total > len(buf) {
				return nil, corruptf("page %d: cell runs past page", pgno)
			}
			c.key = int64(k)
			c.raw, arena = loadCellBytes(arena, buf[off:off+total])
		}
		p.cells = append(p.cells, c)
		p.used += len(c.raw)
	}
	p.tracked = true
	w.parsed[pgno] = p
	return p, nil
}

// deferStore marks a page whose cells changed so its buffer is rebuilt once, when
// the bytes are next needed or at commit.
func (w *writeTx) deferStore(p *wpPage) {
	p.storePending = true
	w.parsed[p.pgno] = p
	w.dirty[p.pgno] = true
}

// flushPendingStores rebuilds every page whose cells changed but whose buffer is
// still stale. The commit path calls it before writing.
func (w *writeTx) flushPendingStores() error {
	if w.allocErr != nil {
		return w.allocErr
	}
	for _, p := range w.parsed {
		if p.storePending {
			if err := w.storePage(p); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *writeTx) storePage(p *wpPage) error {
	// The flag is cleared before the buffer is fetched, because fetching it flushes
	// a pending store and would recurse. A failure here fails the transaction.
	p.storePending = false
	return w.storePageNow(p)
}

func (w *writeTx) storePageNow(p *wpPage) error {
	buf, err := w.mutate(p.pgno)
	if err != nil {
		return err
	}
	ho := p.hdrOff
	headerBytes := 8
	if p.typ == pageInteriorTable {
		headerBytes = 12
	}
	cellBase := ho + headerBytes
	total := 0
	for _, c := range p.cells {
		total += len(c.raw)
	}
	content := w.db.usable - total
	if content < cellBase+2*len(p.cells) {
		return fmt.Errorf("page %d: %d cells do not fit (%d bytes left)", p.pgno, len(p.cells), content-cellBase)
	}
	// Clear the b-tree header and cell pointer area; the cells are written
	// below them and any old bytes there are unreferenced.
	zeroEnd := cellBase + 2*len(p.cells)
	if zeroEnd > len(buf) {
		zeroEnd = len(buf)
	}
	clear(buf[ho:zeroEnd])
	buf[ho] = byte(p.typ)
	buf[ho+1] = 0
	buf[ho+2] = 0
	binary.BigEndian.PutUint16(buf[ho+3:], uint16(len(p.cells)))
	binary.BigEndian.PutUint16(buf[ho+5:], uint16(content))
	buf[ho+7] = 0
	if p.typ == pageInteriorTable {
		binary.BigEndian.PutUint32(buf[ho+8:], p.right)
	}
	// Cells are laid out from the end of the usable area downwards in index
	// order, so appending a cell puts it below the existing ones and moves
	// nothing; a cell whose bytes are already in place is not copied again.
	off := w.db.usable
	for i := 0; i < len(p.cells); i++ {
		c := &p.cells[i]
		off -= len(c.raw)
		binary.BigEndian.PutUint16(buf[cellBase+2*i:], uint16(off))
		if c.serial != p.serial || c.off != off {
			// The cell's bytes are not where this layout puts them: either the
			// page buffer changed (a split copies cells to a new page) or the
			// cell itself changed.
			copy(buf[off:], c.raw)
			c.off = off
			c.serial = p.serial
		}
		c.dirty = false
	}
	content = off
	p.used = total
	p.tracked = true
	p.storePending = false
	p.stored = true
	p.storedCells = len(p.cells)
	p.storedUsed = total
	w.parsed[p.pgno] = p
	return nil
}

// appendPage stores a leaf page whose only change is one cell appended at the
// end: every other cell already sits where the reverse layout puts it, so only
// the header, the new pointer and the new cell are written.
func (w *writeTx) appendPage(p *wpPage) error {
	i := len(p.cells) - 1
	c := &p.cells[i]
	if p.storePending {
		// mutate would flush the pending store, which already accounts for the new
		// cell in storedUsed, and the append offset would then overcount.
		return w.storePage(p)
	}
	buf, err := w.mutate(p.pgno)
	if err != nil {
		return err
	}
	ho := p.hdrOff
	cellBase := ho + pageHeaderBytes(pageLeafTable)
	off := w.db.usable - p.storedUsed - len(c.raw)
	if off < cellBase+2*len(p.cells) {
		// The append does not fit after all; fall back to the full layout.
		return w.storePage(p)
	}
	buf[ho] = byte(p.typ)
	buf[ho+1] = 0
	buf[ho+2] = 0
	binary.BigEndian.PutUint16(buf[ho+3:], uint16(len(p.cells)))
	binary.BigEndian.PutUint16(buf[ho+5:], uint16(off))
	buf[ho+7] = 0
	binary.BigEndian.PutUint16(buf[cellBase+2*i:], uint16(off))
	copy(buf[off:], c.raw)
	c.off = off
	c.serial = p.serial
	c.dirty = false
	p.used = p.storedUsed + len(c.raw)
	p.tracked = true
	p.stored = true
	p.storedCells = len(p.cells)
	p.storedUsed = p.used
	w.parsed[p.pgno] = p
	return nil
}

func pageHeaderBytes(t pageType) int {
	if t == pageInteriorTable {
		return 12
	}
	return 8
}

func (p *wpPage) fits(usable int) bool {
	base := p.hdrOff + pageHeaderBytes(p.typ) + 2*len(p.cells)
	total := p.used
	if !p.tracked {
		// A page built by a caller from a cell slice: sum once here.
		total = cellBytes(p.cells)
	}
	return base+total <= usable
}

func (w *writeTx) insertTable(root uint32, rowid int64, cell wpCell) error {
	res, err := w.insertInto(root, rowid, cell)
	if err != nil {
		return err
	}
	if res == nil || res.rootDone {
		return nil
	}
	old, err := w.loadPage(root)
	if err != nil {
		return err
	}
	// The root's old content becomes the left child. For page 1 only the
	// b-tree area moves; the database header stays on page 1.
	leftPg, _ := w.alloc()
	copyPage := *old
	copyPage.serial = w.nextSerial()
	copyPage.pgno = leftPg
	copyPage.hdrOff = 0
	if err := w.storePage(&copyPage); err != nil {
		return err
	}
	rootPage := &wpPage{
		pgno:   root,
		hdrOff: old.hdrOff,
		typ:    pageInteriorTable,
		cells:  []wpCell{newInteriorCell(leftPg, res.leftMax)},
		right:  res.right,
	}
	return w.storePage(rootPage)
}

func (w *writeTx) insertInto(pgno uint32, rowid int64, cell wpCell) (*splitResult, error) {
	p, err := w.loadPage(pgno)
	if err != nil {
		return nil, err
	}
	switch p.typ {
	case pageLeafTable:
		i := len(p.cells)
		if i == 0 || p.cells[i-1].key < rowid {
			// Strictly increasing rowids, the common case, need no search.
		} else {
			i = sort.Search(len(p.cells), func(i int) bool { return p.cells[i].key >= rowid })
			if i < len(p.cells) && p.cells[i].key == rowid {
				return nil, fmt.Errorf("%w: rowid %d already exists", ErrConstraint, rowid)
			}
		}
		if i == len(p.cells) && p.stored && p.storedCells == len(p.cells) {
			// A row appended at the end of a page this transaction already laid
			// out: only the new cell moves.
			p.cells = append(p.cells, cell)
			p.used += len(cell.raw)
			if p.fits(w.db.usable) {
				return nil, w.appendPage(p)
			}
			return w.splitLeaf(p)
		}
		p.cells = insertCellAt(p.cells, i, cell)
		p.used += len(cell.raw)
		if p.fits(w.db.usable) {
			return nil, w.storePage(p)
		}
		return w.splitLeaf(p)
	case pageInteriorTable:
		i := sort.Search(len(p.cells), func(i int) bool { return p.cells[i].key >= rowid })
		child := p.right
		if i < len(p.cells) {
			child = p.cells[i].left
		}
		res, err := w.insertInto(child, rowid, cell)
		if err != nil || res == nil {
			return nil, err
		}
		if i < len(p.cells) {
			oldKey := p.cells[i].key
			oldLen := len(p.cells[i].raw)
			p.cells[i] = newInteriorCell(p.cells[i].left, res.leftMax)
			p.used += len(p.cells[i].raw) - oldLen
			added := newInteriorCell(res.right, oldKey)
			p.cells = insertCellAt(p.cells, i+1, added)
			p.used += len(added.raw)
		} else {
			oldRight := p.right
			p.right = res.right
			added := newInteriorCell(oldRight, res.leftMax)
			p.cells = append(p.cells, added)
			p.used += len(added.raw)
		}
		if p.fits(w.db.usable) {
			return nil, w.storePage(p)
		}
		return w.splitInterior(p)
	}
	return nil, fmt.Errorf("%w: page type %d", ErrUnsupported, p.typ)
}

func newInteriorCell(left uint32, key int64) wpCell {
	raw := make([]byte, 4, 4+9)
	binary.BigEndian.PutUint32(raw, left)
	raw = appendVarint(raw, uint64(key))
	return wpCell{raw: raw, key: key, left: left}
}

func insertCellAt(cells []wpCell, i int, c wpCell) []wpCell {
	cells = append(cells, wpCell{})
	copy(cells[i+1:], cells[i:])
	cells[i] = c
	return cells
}

func (w *writeTx) splitLeaf(p *wpPage) (*splitResult, error) {
	n := len(p.cells)
	// One pass of cell sizes, so testing every split point costs O(1) each
	// instead of recounting both halves.
	prefix := w.splitPrefix[:0]
	if cap(prefix) < n+1 {
		prefix = make([]int, 0, n+1)
	}
	prefix = append(prefix, 0)
	for _, c := range p.cells {
		prefix = append(prefix, prefix[len(prefix)-1]+len(c.raw))
	}
	w.splitPrefix = prefix
	total := prefix[n]
	usable := w.db.usable
	best := -1
	bestDiff := math.MaxInt
	for s := 1; s < n; s++ {
		leftBytes := prefix[s]
		rightBytes := total - leftBytes
		if p.hdrOff+pageHeaderBytes(pageLeafTable)+2*s+leftBytes > usable {
			continue
		}
		if pageHeaderBytes(pageLeafTable)+2*(n-s)+rightBytes > usable {
			continue
		}
		d := leftBytes - rightBytes
		if d < 0 {
			d = -d
		}
		if d < bestDiff {
			best, bestDiff = s, d
		}
	}
	if best < 0 {
		if p.pgno == 1 {
			return w.splitRootLeafWhenPageOneIsFull(p)
		}
		return nil, fmt.Errorf("page %d: cannot split a leaf with %d cells", p.pgno, n)
	}
	// Each parsed page owns its cell array, because both halves keep growing with
	// later inserts, so the halves cannot share this page's array.
	leftCells := append(make([]wpCell, 0, best), p.cells[:best]...)
	rightCells := append(make([]wpCell, 0, n-best), p.cells[best:]...)
	p.cells = leftCells
	if err := w.storePage(p); err != nil {
		return nil, err
	}
	rp, rbuf := w.alloc()
	rbuf[0] = byte(pageLeafTable)
	right := &wpPage{pgno: rp, typ: pageLeafTable, cells: rightCells}
	if err := w.storePage(right); err != nil {
		return nil, err
	}
	return &splitResult{leftMax: p.cells[len(p.cells)-1].key, right: rp}, nil
}

// splitRootLeafWhenPageOneIsFull handles the case where the schema root is a
// leaf whose cells cannot be divided between page 1 and a normal page. SQLite
// turns page 1 into an interior page with children on ordinary pages; with one
// cell that means an interior page with no cells and one right child.
func (w *writeTx) splitRootLeafWhenPageOneIsFull(p *wpPage) (*splitResult, error) {
	n := len(p.cells)
	if n == 1 {
		rp, _ := w.alloc()
		right := &wpPage{pgno: rp, typ: pageLeafTable, cells: append([]wpCell(nil), p.cells...)}
		if err := w.storePage(right); err != nil {
			return nil, err
		}
		root := &wpPage{pgno: 1, hdrOff: headerSize, typ: pageInteriorTable, right: rp}
		if err := w.storePage(root); err != nil {
			return nil, err
		}
		return &splitResult{rootDone: true}, nil
	}
	// Both halves must fit an ordinary page. A single cell always does.
	best := -1
	for s := 1; s < n; s++ {
		left := &wpPage{hdrOff: 0, typ: pageLeafTable, cells: p.cells[:s]}
		right := &wpPage{typ: pageLeafTable, cells: p.cells[s:]}
		if left.fits(w.db.usable) && right.fits(w.db.usable) {
			best = s
			break
		}
	}
	if best < 0 {
		return nil, fmt.Errorf("page 1: cannot split a leaf with %d cells", n)
	}
	lp, _ := w.alloc()
	left := &wpPage{pgno: lp, typ: pageLeafTable, cells: append([]wpCell(nil), p.cells[:best]...)}
	if err := w.storePage(left); err != nil {
		return nil, err
	}
	rp, _ := w.alloc()
	right := &wpPage{pgno: rp, typ: pageLeafTable, cells: append([]wpCell(nil), p.cells[best:]...)}
	if err := w.storePage(right); err != nil {
		return nil, err
	}
	root := &wpPage{
		pgno:   1,
		hdrOff: headerSize,
		typ:    pageInteriorTable,
		cells:  []wpCell{newInteriorCell(lp, left.cells[len(left.cells)-1].key)},
		right:  rp,
	}
	if err := w.storePage(root); err != nil {
		return nil, err
	}
	return &splitResult{rootDone: true}, nil
}

func (w *writeTx) splitInterior(p *wpPage) (*splitResult, error) {
	n := len(p.cells)
	if n < 3 {
		return nil, fmt.Errorf("page %d: cannot split an interior page with %d cells", p.pgno, n)
	}
	// The promoted key leaves the page, so the right half starts at s+1.
	prefix := w.splitPrefix[:0]
	if cap(prefix) < n+1 {
		prefix = make([]int, 0, n+1)
	}
	prefix = append(prefix, 0)
	for _, c := range p.cells {
		prefix = append(prefix, prefix[len(prefix)-1]+len(c.raw))
	}
	w.splitPrefix = prefix
	total := prefix[n]
	usable := w.db.usable
	best := -1
	bestDiff := math.MaxInt
	for s := 1; s < n-1; s++ {
		leftBytes := prefix[s]
		rightBytes := total - prefix[s+1]
		if p.hdrOff+pageHeaderBytes(pageInteriorTable)+2*s+leftBytes > usable {
			continue
		}
		if pageHeaderBytes(pageInteriorTable)+2*(n-s-1)+rightBytes > usable {
			continue
		}
		d := leftBytes - rightBytes
		if d < 0 {
			d = -d
		}
		if d < bestDiff {
			best, bestDiff = s, d
		}
	}
	if best < 0 {
		return nil, fmt.Errorf("page %d: cannot split an interior page with %d cells", p.pgno, n)
	}
	promoted := p.cells[best].key
	leftCells := append([]wpCell(nil), p.cells[:best]...)
	rightCells := append([]wpCell(nil), p.cells[best+1:]...)
	leftRight := p.cells[best].left
	rightRight := p.right
	p.cells = leftCells
	p.right = leftRight
	if err := w.storePage(p); err != nil {
		return nil, err
	}
	rp, rbuf := w.alloc()
	rbuf[0] = byte(pageInteriorTable)
	right := &wpPage{pgno: rp, typ: pageInteriorTable, cells: rightCells, right: rightRight}
	if err := w.storePage(right); err != nil {
		return nil, err
	}
	return &splitResult{leftMax: promoted, right: rp}, nil
}

func cellBytes(cells []wpCell) int {
	n := 0
	for _, c := range cells {
		n += len(c.raw)
	}
	return n
}

// buildLeafCell creates a table leaf cell, writing overflow pages when the
// record does not fit locally.
// copyIndexKey returns key with its own values array and its text and blob bytes
// copied, because an index page keeps the key for later comparisons and the
// caller's buffers are reused.
func (w *writeTx) copyIndexKey(key []Value) []Value {
	if len(key) == 0 {
		return nil
	}
	out := w.keyArena.copyOf(key)
	for i := range out {
		if k := out[i].Kind; k == KindText || k == KindBlob {
			if n := len(out[i].Bytes); n > 0 {
				b := w.cellBytes(n)
				copy(b, out[i].Bytes)
				out[i].Bytes = b
			}
		}
	}
	return out
}

// indexPayload encodes an index key into the transaction's scratch buffer.
func (w *writeTx) indexPayload(key []Value) []byte {
	w.indexRec = encodeRecordInto(w.indexRec[:0], key)
	return w.indexRec
}

// cellBytes carves n bytes out of the transaction's cell arena.
func (w *writeTx) cellBytes(n int) []byte {
	if n > len(w.cellArena) {
		size := 64 << 10
		if n > size {
			size = n
		}
		w.cellArena = make([]byte, size)
	}
	out := w.cellArena[:n:n]
	w.cellArena = w.cellArena[n:]
	return out
}

func (w *writeTx) buildLeafCell(rowid int64, payload []byte) (wpCell, error) {
	maxLocal := w.db.usable - 35
	local := len(payload)
	if local > maxLocal {
		local = w.db.localPayloadSize(len(payload), true)
	}
	cell := w.cellBytes(9 + 9 + local + 4)[:0]
	cell = appendVarint(cell, uint64(len(payload)))
	cell = appendVarint(cell, uint64(rowid))
	cell = append(cell, payload[:local]...)
	if local < len(payload) {
		rest := payload[local:]
		chunk := w.db.usable - 4
		count := (len(rest) + chunk - 1) / chunk
		pages := make([]uint32, count)
		for i := range pages {
			pgno, _ := w.alloc()
			pages[i] = pgno
		}
		for i, pgno := range pages {
			p, _ := w.page(pgno)
			next := uint32(0)
			if i+1 < len(pages) {
				next = pages[i+1]
			}
			binary.BigEndian.PutUint32(p[0:4], next)
			n := len(rest) - i*chunk
			if n > chunk {
				n = chunk
			}
			copy(p[4:4+n], rest[i*chunk:i*chunk+n])
		}
		cell = binary.BigEndian.AppendUint32(cell, pages[0])
	}
	return wpCell{raw: cell, key: rowid}, nil
}

func appendVarint(dst []byte, v uint64) []byte {
	if v <= 0x7f {
		return append(dst, byte(v))
	}
	var buf [9]byte
	if v > 0x00ffffffffffffff {
		buf[8] = byte(v)
		v >>= 8
		for i := 7; i >= 0; i-- {
			buf[i] = byte(v&0x7f) | 0x80
			v >>= 7
		}
		return append(dst, buf[:]...)
	}
	n := 0
	for v > 0 {
		buf[n] = byte(v & 0x7f)
		v >>= 7
		n++
	}
	for i := n - 1; i >= 0; i-- {
		b := buf[i]
		if i != 0 {
			b |= 0x80
		}
		dst = append(dst, b)
	}
	return dst
}

func (w *writeTx) maxRowid(root uint32) (int64, error) {
	pgno := root
	for depth := 0; depth < maxBtreeDepth; depth++ {
		p, err := w.loadPage(pgno)
		if err != nil {
			return 0, err
		}
		if p.typ == pageLeafTable {
			if len(p.cells) == 0 {
				return 0, nil
			}
			return p.cells[len(p.cells)-1].key, nil
		}
		pgno = p.right
	}
	return 0, corruptf("table rooted at page %d is too deep", root)
}

func encodeHeader(p []byte, h Header) {
	copy(p[0:16], "SQLite format 3\x00")
	ps := h.PageSize
	if ps == 65536 {
		binary.BigEndian.PutUint16(p[16:18], 1)
	} else {
		binary.BigEndian.PutUint16(p[16:18], uint16(ps))
	}
	p[18] = h.WriteVersion
	p[19] = h.ReadVersion
	p[20] = byte(h.Reserved)
	p[21] = byte(h.MaxPayloadFrac)
	p[22] = byte(h.MinPayloadFrac)
	p[23] = byte(h.LeafPayloadFrac)
	binary.BigEndian.PutUint32(p[24:28], h.FileChangeCounter)
	binary.BigEndian.PutUint32(p[28:32], h.PageCount)
	binary.BigEndian.PutUint32(p[32:36], h.FreelistTrunk)
	binary.BigEndian.PutUint32(p[36:40], h.FreelistPages)
	binary.BigEndian.PutUint32(p[40:44], h.SchemaCookie)
	binary.BigEndian.PutUint32(p[44:48], h.SchemaFormat)
	binary.BigEndian.PutUint32(p[48:52], uint32(h.DefaultCacheSize))
	binary.BigEndian.PutUint32(p[52:56], h.LargestRootPage)
	binary.BigEndian.PutUint32(p[56:60], uint32(h.Encoding))
	binary.BigEndian.PutUint32(p[60:64], h.UserVersion)
	binary.BigEndian.PutUint32(p[64:68], h.IncrVacuum)
	binary.BigEndian.PutUint32(p[68:72], h.ApplicationID)
	binary.BigEndian.PutUint32(p[92:96], h.VersionValidFor)
	binary.BigEndian.PutUint32(p[96:100], h.SQLiteVersion)
}

const sqliteVersionNumber = 3054001

// ---------------------------------------------------------------------------
// table creation and row insertion

func (t *Tx) createTable(sql string) (*Table, error) {
	name, ifNotExists, err := parseCreateTableName(sql)
	if err != nil {
		return nil, err
	}
	key := foldName(name)
	if old, ok := t.tables[key]; ok {
		if ifNotExists {
			return old, nil
		}
		return nil, fmt.Errorf("%w: table %s already exists", ErrConstraint, name)
	}
	cols, cons, wr, strict, err := ParseCreateTableFull(sql)
	if err != nil {
		return nil, fmt.Errorf("CREATE TABLE %s: %w", name, err)
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("CREATE TABLE %s: no columns", name)
	}
	for _, c := range cols {
		if c.Generated != "" {
			if wr {
				return nil, fmt.Errorf("%w: generated column in WITHOUT ROWID table", ErrUnsupported)
			}
			if c.PK || c.IsRowidAlias() {
				return nil, fmt.Errorf("%w: generated primary key %s", ErrUnsupported, c.Name)
			}
			e, err := parseExprText(c.Generated)
			if err != nil {
				return nil, fmt.Errorf("generated column %s: %w", c.Name, err)
			}
			if exprHasAggregate(e) {
				return nil, fmt.Errorf("%w: aggregate in generated column %s", ErrUnsupported, c.Name)
			}
		}
		if c.Conflict != "" {
			return nil, fmt.Errorf("%w: column constraint on %s", ErrUnsupported, c.Name)
		}
		if c.Autoincrement && (wr || !c.PK || !c.IsRowidAlias()) {
			return nil, fmt.Errorf("%w: AUTOINCREMENT needs a rowid INTEGER PRIMARY KEY on %s", ErrUnsupported, c.Name)
		}
		if c.Default != "" && (c.Generated != "" || c.Autoincrement || c.IsRowidAlias()) {
			return nil, fmt.Errorf("%w: column default on %s", ErrUnsupported, c.Name)
		}
		if strict && !validStrictType(c.Type) {
			return nil, fmt.Errorf("%w: STRICT type %q on %s", ErrUnsupported, c.Type, c.Name)
		}

		if c.PKDesc {
			return nil, fmt.Errorf("%w: descending primary key on %s", ErrUnsupported, c.Name)
		}
	}
	for _, c := range cons {
		if c.Kind == "PRIMARY" {
			continue
		}
		if c.Kind == "CHECK" {
			continue
		}
		if c.Kind == "UNIQUE" && !wr {
			continue
		}
		if c.Kind == "FOREIGN" && c.Foreign != nil && !wr {
			continue
		}
		return nil, fmt.Errorf("%w: table constraint %s", ErrUnsupported, c.Kind)
	}
	var pkOrder []string
	if wr {
		for _, c := range cons {
			if c.Kind == "PRIMARY" && len(c.Columns) > 0 {
				pkOrder = append(pkOrder, c.Columns...)
				break
			}
		}
		if len(pkOrder) == 0 {
			for _, c := range cols {
				if c.PK {
					pkOrder = append(pkOrder, c.Name)
				}
			}
		}
		if len(pkOrder) == 0 {
			return nil, fmt.Errorf("%w: WITHOUT ROWID table %s needs a PRIMARY KEY", ErrConstraint, name)
		}
	}
	var root uint32
	if wr {
		root = t.w.allocLeafIndex()
	} else {
		root = t.w.allocLeafTable()
		t.nextRow[root] = 1
	}
	rowid, err := t.w.maxRowid(1)
	if err != nil {
		return nil, err
	}
	rowid++
	rec := encodeRecord([]Value{
		{Kind: KindText, Bytes: []byte("table")},
		{Kind: KindText, Bytes: []byte(name)},
		{Kind: KindText, Bytes: []byte(name)},
		{Kind: KindInt, Int: int64(root)},
		{Kind: KindText, Bytes: []byte(sql)},
	})
	cell, err := t.w.buildLeafCell(rowid, rec)
	if err != nil {
		return nil, err
	}
	if err := t.w.insertTable(1, rowid, cell); err != nil {
		return nil, err
	}
	t.w.hdr.SchemaCookie++
	auto := false
	for _, c := range cols {
		if c.Autoincrement {
			auto = true
		}
	}
	tab := &Table{
		Entry:         Entry{Type: "table", Name: name, TblName: name, RootPage: root, SQL: sql},
		Columns:       cols,
		Strict:        strict,
		WithoutRowid:  wr,
		PKOrder:       pkOrder,
		Autoincrement: auto,
	}
	tab.ColumnsOK = true
	tab.RowidAlias = -1
	if !wr {
		for _, c := range cons {
			if c.Kind == "PRIMARY" && len(c.Columns) > 0 {
				tab.UniqueSets = append(tab.UniqueSets, append([]string(nil), c.Columns...))
			}
		}
		for _, c := range cols {
			if c.PK && !c.IsRowidAlias() {
				tab.UniqueSets = append(tab.UniqueSets, []string{c.Name})
			}
		}
	}
	for _, c := range cols {
		if c.Check != "" {
			tab.Checks = append(tab.Checks, c.Check)
		}
		if c.Unique {
			tab.UniqueSets = append(tab.UniqueSets, []string{c.Name})
		}
	}
	for _, c := range cons {
		if c.Kind == "CHECK" && c.Check != "" {
			tab.Checks = append(tab.Checks, c.Check)
		}
		if c.Kind == "UNIQUE" && len(c.Columns) > 0 {
			tab.UniqueSets = append(tab.UniqueSets, append([]string(nil), c.Columns...))
		}
		if c.Kind == "FOREIGN" && c.Foreign != nil {
			fk := *c.Foreign
			fk.ChildColumns = append([]string(nil), c.Columns...)
			tab.ForeignKeys = append(tab.ForeignKeys, fk)
		}
	}
	for _, c := range cols {
		if c.References != nil {
			fk := *c.References
			fk.ChildColumns = []string{c.Name}
			tab.ForeignKeys = append(tab.ForeignKeys, fk)
		}
	}
	if !wr {
		for i := range cols {
			if cols[i].IsRowidAlias() {
				tab.RowidAlias = i
				break
			}
		}
	}
	tab.prepareExprs()
	t.tables[key] = tab
	if auto {
		if err := t.ensureSequenceTable(); err != nil {
			return nil, err
		}
	}
	for _, set := range tab.UniqueSets {
		if err := t.addUniqueConstraint(tab, set); err != nil {
			return nil, err
		}
	}
	return tab, nil
}

func (t *Tx) addUniqueConstraint(tab *Table, cols []string) error {
	if len(cols) == 0 {
		return nil
	}
	root := t.w.allocLeafIndex()
	name := fmt.Sprintf("sqlite_autoindex_%s_%d", tab.Name, len(t.indexesByTable[foldName(tab.Name)])+1)
	rowid, err := t.w.maxRowid(1)
	if err != nil {
		return err
	}
	rowid++
	rec := encodeRecord([]Value{
		{Kind: KindText, Bytes: []byte("index")},
		{Kind: KindText, Bytes: []byte(name)},
		{Kind: KindText, Bytes: []byte(tab.Name)},
		{Kind: KindInt, Int: int64(root)},
		{Kind: KindNull},
	})
	cell, err := t.w.buildLeafCell(rowid, rec)
	if err != nil {
		return err
	}
	if err := t.w.insertTable(1, rowid, cell); err != nil {
		return err
	}
	idx := &Index{
		Entry:     Entry{Type: "index", Name: name, TblName: tab.Name, RootPage: root},
		Table:     tab.Name,
		Columns:   append([]string(nil), cols...),
		Exprs:     append([]string(nil), cols...),
		Unique:    true,
		Supported: true,
	}
	if err := idx.resolve(tab); err != nil {
		return err
	}
	t.indexesAll = append(t.indexesAll, idx)
	t.indexesByTable[foldName(tab.Name)] = append(t.indexesByTable[foldName(tab.Name)], idx)
	return t.w.rebuildIndex(idx, tab)
}

func (t *Tx) ensureSequenceTable() error {
	if _, ok := t.tables[foldName("sqlite_sequence")]; ok {
		return nil
	}
	_, err := t.createTable("CREATE TABLE sqlite_sequence(name,seq)")
	return err
}

func (t *Tx) sequenceValue(name string) (int64, int64, bool, error) {
	seqTab := t.tables[foldName("sqlite_sequence")]
	if seqTab == nil {
		return 0, 0, false, nil
	}
	var rowid, seq int64
	found := false
	err := t.w.scanTable(seqTab, func(id int64, vals []Value) error {
		if len(vals) >= 2 && vals[0].Text(EncUTF8) == name && vals[1].Kind == KindInt {
			rowid, seq, found = id, vals[1].Int, true
		}
		return nil
	})
	return rowid, seq, found, err
}

func (t *Tx) setSequence(name string, seq int64) error {
	if err := t.ensureSequenceTable(); err != nil {
		return err
	}
	rowid, old, found, err := t.sequenceValue(name)
	if err != nil {
		return err
	}
	if found && old >= seq {
		return nil
	}
	vals := []Value{Text(name), Int(seq)}
	if found {
		return t.update("sqlite_sequence", rowid, vals)
	}
	_, err = t.insert("sqlite_sequence", 0, vals, false)
	return err
}

func (t *Tx) insert(table string, rowid int64, values []Value, explicit bool) (int64, error) {
	return t.insertRow(table, rowid, values, explicit, false)
}

// ftsOwnerOf returns the full text table whose documents a shadow table holds,
// or "" for any other table. Writing a document marks its postings for rebuild
// at commit.
func (t *Tx) ftsOwnerOf(name string) string {
	if !strings.HasSuffix(name, "_content") || len(name) <= len("_content") {
		return ""
	}
	base := name[:len(name)-len("_content")]
	if base == "" {
		return ""
	}
	tab := t.tables[foldName(base)]
	if tab == nil || !tab.Virtual || !isBasicFTSModule(tab.Module) {
		return ""
	}
	return base
}

// noteFTSWrite marks the postings of a full text table dirty when the table
// that is about to change is one of its document shadows.
func (t *Tx) noteFTSWrite(name string) {
	if owner := t.ftsOwnerOf(name); owner != "" {
		t.ftsMarkDirty(owner)
	}
}

func pkIndexForTable(tab *Table) *Index {
	idx := &Index{Entry: Entry{Name: tab.Name, RootPage: tab.RootPage}, Table: tab.Name, keyLen: len(tab.PKOrder)}
	for _, name := range tab.PKOrder {
		ci := columnIndex(tab, name)
		if ci < 0 {
			continue
		}
		idx.cols = append(idx.cols, ci)
		idx.Desc = append(idx.Desc, tab.Columns[ci].PKDesc)
		idx.Collations = append(idx.Collations, tab.Columns[ci].Collate)
	}
	return idx
}

func withoutRowidKey(tab *Table, vals []Value) []Value {
	key := make([]Value, 0, len(tab.PKOrder))
	for _, name := range tab.PKOrder {
		ci := columnIndex(tab, name)
		if ci >= 0 && ci < len(vals) {
			key = append(key, vals[ci])
		}
	}
	return key
}

func withoutRowidStorage(tab *Table, vals []Value) []Value {
	pk := make(map[string]bool, len(tab.PKOrder))
	for _, name := range tab.PKOrder {
		pk[foldName(name)] = true
	}
	out := make([]Value, 0, len(vals))
	for _, name := range tab.PKOrder {
		ci := columnIndex(tab, name)
		if ci >= 0 && ci < len(vals) {
			out = append(out, vals[ci])
		}
	}
	for i, c := range tab.Columns {
		if pk[foldName(c.Name)] || i >= len(vals) {
			continue
		}
		out = append(out, vals[i])
	}
	return out
}

func withoutRowidDeclValues(tab *Table, stored []Value) []Value {
	pkPos := make(map[string]int, len(tab.PKOrder))
	for i, name := range tab.PKOrder {
		pkPos[foldName(name)] = i
	}
	declPos := make([]int, len(tab.Columns))
	next := len(tab.PKOrder)
	for i, c := range tab.Columns {
		if p, ok := pkPos[foldName(c.Name)]; ok {
			declPos[i] = p
			continue
		}
		declPos[i] = next
		next++
	}
	out := make([]Value, len(tab.Columns))
	for i := range out {
		if declPos[i] < len(stored) {
			out[i] = stored[declPos[i]]
		}
	}
	return out
}

func (t *Tx) replaceConflicts(tab *Table, rowid int64, vals []Value) error {
	if rowid != 0 {
		if _, exists, err := t.w.getRow(tab, rowid); err != nil {
			return err
		} else if exists {
			if err := t.delete(tab.Name, rowid); err != nil {
				return err
			}
		}
	}
	for _, idx := range t.indexesByTable[foldName(tab.Name)] {
		if !idx.Unique || len(idx.cols) == 0 {
			continue
		}
		ok, err := idx.matches(tab, rowid, vals)
		if err != nil || !ok {
			continue
		}
		key := idx.keyValues(tab, rowid, vals)
		skip := false
		for _, v := range key[:len(idx.cols)] {
			if v.Kind == KindNull {
				skip = true
			}
		}
		if skip {
			continue
		}
		ids, err := t.w.indexConflictRowids(idx, key[:len(idx.cols)])
		if err != nil {
			return err
		}
		for _, id := range ids {
			if id == rowid {
				continue
			}
			if err := t.delete(tab.Name, id); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *Tx) preflightInsert(tab *Table, rowid int64, vals []Value, checkRowid bool) error {
	if t.skipIndex[foldName(tab.Name)] {
		return nil
	}
	if checkRowid && rowid != 0 {
		if _, exists, err := t.w.getRow(tab, rowid); err != nil {
			return err
		} else if exists {
			return fmt.Errorf("%w: UNIQUE constraint failed: %s rowid", ErrConstraint, tab.Name)
		}
	}
	for _, idx := range t.indexesByTable[foldName(tab.Name)] {
		if !idx.Unique || len(idx.cols) == 0 {
			continue
		}
		ok, err := idx.matches(tab, rowid, vals)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		key := idx.keyValues(tab, rowid, vals)
		skip := false
		for _, v := range key[:len(idx.cols)] {
			if v.Kind == KindNull {
				skip = true
			}
		}
		if skip {
			continue
		}
		exists, err := t.w.indexPrefixExists(idx, idx.RootPage, key[:len(idx.cols)])
		if err != nil {
			return err
		}
		if exists {
			return fmt.Errorf("%w: UNIQUE constraint failed: %s", ErrConstraint, idx.Name)
		}
	}
	return nil
}

func (t *Tx) insertWithoutRowid(tab *Table, values []Value, suppressTriggers bool) (int64, error) {
	if t.blocked[foldName(tab.Name)] {
		return 0, fmt.Errorf("%w: table %s has an unsupported index or trigger", ErrUnsupported, tab.Name)
	}
	if len(values) > len(tab.Columns) {
		return 0, fmt.Errorf("%w: %d values for %d columns", ErrConstraint, len(values), len(tab.Columns))
	}
	vals := make([]Value, len(tab.Columns))
	copy(vals, values)
	for i := len(values); i < len(vals); i++ {
		vals[i] = defaultValue(tab, i)
	}
	applyBaseAffinity(tab, vals)
	if err := strictValues(tab, vals); err != nil {
		return 0, err
	}
	if err := checkConstraints(tab, 0, vals, t.ignoreChecks); err != nil {
		return 0, err
	}
	if err := t.checkForeignKeys(tab, vals); err != nil {
		return 0, err
	}
	key := withoutRowidKey(tab, vals)
	if len(key) != len(tab.PKOrder) {
		return 0, fmt.Errorf("%w: primary key for %s", ErrConstraint, tab.Name)
	}
	for _, v := range key {
		if v.Kind == KindNull {
			return 0, fmt.Errorf("%w: NOT NULL constraint failed: %s", ErrConstraint, tab.Name)
		}
	}
	idx := pkIndexForTable(tab)
	exists, err := t.w.indexPrefixExists(idx, tab.RootPage, key)
	if err != nil {
		return 0, err
	}
	if exists && t.w.deferredKeyDeleted(tab, key) {
		// The old entry is still in the tree because its removal waits for the
		// rebuild; the new row takes its place.
		rec := encodeRecord(withoutRowidStorage(tab, vals))
		if err := t.w.replaceIndexEntry(idx, tab.RootPage, key, rec); err != nil {
			return 0, err
		}
		if deleted := t.w.wrDeleted[tab]; deleted != nil {
			delete(deleted, string(encodeRecord(key)))
		}
		if !suppressTriggers {
			if err := t.fireTriggers("AFTER", "INSERT", tab, nil, triggerRow(tab, 0, vals), nil); err != nil && err != errTriggerIgnore {
				return 0, err
			}
		}
		return 0, nil
	}
	if exists {
		if t.replace {
			if err := t.deleteWithoutRowidRaw(tab, t.mustScanWithoutRowid(tab, key)); err != nil {
				return 0, err
			}
		} else {
			return 0, fmt.Errorf("%w: UNIQUE constraint failed: %s", ErrConstraint, tab.Name)
		}
	}
	rec := encodeRecord(withoutRowidStorage(tab, vals))
	newRow := triggerRow(tab, 0, vals)
	if !suppressTriggers {
		if err := t.fireTriggers("BEFORE", "INSERT", tab, nil, newRow, nil); err != nil {
			if err == errTriggerIgnore {
				return 0, nil
			}
			return 0, err
		}
	}
	if err := t.w.insertIndex(idx, tab.RootPage, key, rec); err != nil {
		return 0, err
	}
	for _, sx := range t.indexesByTable[foldName(tab.Name)] {
		if err := t.w.indexInsert(sx, tab, 0, vals); err != nil {
			return 0, err
		}
	}
	if err := t.addReturning(0, vals); err != nil {
		return 0, err
	}
	if !suppressTriggers {
		if err := t.fireTriggers("AFTER", "INSERT", tab, nil, newRow, nil); err != nil && err != errTriggerIgnore {
			return 0, err
		}
	}
	return 0, nil
}

func (t *Tx) mustScanWithoutRowid(tab *Table, key []Value) []Value {
	var found []Value
	_ = t.w.scanWithoutRowidWrite(tab, func(vals []Value) error {
		if equalValues(withoutRowidKey(tab, vals), key) {
			found = vals
		}
		return nil
	})
	return found
}

func (t *Tx) deleteWithoutRowid(tab *Table, vals []Value) error {
	oldRow := triggerRow(tab, 0, vals)
	if err := t.fireTriggers("BEFORE", "DELETE", tab, oldRow, nil, nil); err != nil {
		if err == errTriggerIgnore {
			return nil
		}
		return err
	}
	if err := t.handleParentDelete(tab, 0, vals); err != nil {
		return err
	}
	if err := t.deleteWithoutRowidRaw(tab, vals); err != nil {
		return err
	}
	if err := t.fireTriggers("AFTER", "DELETE", tab, oldRow, nil, nil); err != nil && err != errTriggerIgnore {
		return err
	}
	return nil
}

func (t *Tx) deleteWithoutRowidRaw(tab *Table, vals []Value) error {
	for _, sx := range t.indexesByTable[foldName(tab.Name)] {
		if err := t.w.indexDelete(sx, tab, 0, vals); err != nil {
			return err
		}
	}
	key := withoutRowidKey(tab, vals)
	idx := pkIndexForTable(tab)
	found, _, err := t.w.deleteIndexKey(idx, tab.RootPage, key, true)
	if err == errIndexKeyInInterior || err == errIndexNeedsRebuild {
		if t.w.indexRebuild == nil {
			t.w.indexRebuild = make(map[*Index]*Table)
		}
		t.w.indexRebuild[idx] = tab
		if t.w.wrDeleted[tab] == nil {
			t.w.wrDeleted[tab] = make(map[string]bool)
		}
		t.w.wrDeleted[tab][string(encodeRecord(key))] = true
		return nil
	}
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: primary key", ErrNoRow)
	}
	return nil
}

func (t *Tx) updateWithoutRowid(tab *Table, oldVals, newVals []Value) error {
	applyBaseAffinity(tab, newVals)
	if err := strictValues(tab, newVals); err != nil {
		return err
	}
	oldRow := triggerRow(tab, 0, oldVals)
	newRow := triggerRow(tab, 0, newVals)
	if err := t.fireTriggers("BEFORE", "UPDATE", tab, oldRow, newRow, changedColumns(tab, oldRow, newRow)); err != nil {
		if err == errTriggerIgnore {
			return nil
		}
		return err
	}
	if err := t.deleteWithoutRowidRaw(tab, oldVals); err != nil {
		return err
	}
	t.suppressReturning = true
	_, insErr := t.insertWithoutRowid(tab, newVals, true)
	t.suppressReturning = false
	if insErr != nil {
		return insErr
	}
	if err := t.addReturning(0, newVals); err != nil {
		return err
	}
	if err := t.handleParentUpdate(tab, 0, oldVals, 0, newVals); err != nil {
		return err
	}
	if err := t.fireTriggers("AFTER", "UPDATE", tab, oldRow, newRow, changedColumns(tab, oldRow, newRow)); err != nil && err != errTriggerIgnore {
		return err
	}
	return nil
}

func (t *Tx) scanWithoutRowidWrite(tab *Table, fn func(vals []Value) error) error {
	return t.w.scanWithoutRowidWrite(tab, fn)
}

func (w *writeTx) scanWithoutRowidWrite(tab *Table, fn func(vals []Value) error) error {
	var walk func(pgno uint32) error
	walk = func(pgno uint32) error {
		p, err := w.loadIndexPage(pgno)
		if err != nil {
			return err
		}
		if p.typ == pageLeafIndex {
			for _, c := range p.cells {
				payload, err := w.indexCellPayload(c.raw)
				if err != nil {
					return err
				}
				stored, err := DecodeRecord(payload)
				if err != nil {
					return err
				}
				if err := fn(withoutRowidDeclValues(tab, stored)); err != nil {
					return err
				}
			}
			return nil
		}
		// A WITHOUT ROWID table stores each row once, in a leaf or in an interior
		// page, so both are walked.
		for _, c := range p.cells {
			if err := walk(c.left); err != nil {
				return err
			}
			payload, err := w.indexCellPayload(c.raw[4:])
			if err != nil {
				return err
			}
			stored, err := DecodeRecord(payload)
			if err != nil {
				return err
			}
			if err := fn(withoutRowidDeclValues(tab, stored)); err != nil {
				return err
			}
		}
		return walk(p.right)
	}
	return walk(tab.RootPage)
}

// writableModule reports whether a virtual table's module accepts writes. The
// rest of them answer queries only.
func writableModule(module string) bool {
	switch module {
	case "fts3", "fts4", "fts5", "rtree", "rtree_i32", "zipfile":
		return true
	}
	return false
}

// checkWritable refuses a write to a virtual table whose module is read only,
// with the message the C library uses.
func checkWritable(tab *Table) error {
	if tab != nil && tab.Virtual && !writableModule(tab.Module) {
		return fmt.Errorf("table %s may not be modified", tab.Name)
	}
	return nil
}

func (t *Tx) insertRow(table string, rowid int64, values []Value, explicit, suppressTriggers bool) (int64, error) {
	t.noteFTSWrite(table)
	key := foldName(table)
	tab, ok := t.tables[key]
	if !ok {
		if v := t.views[key]; v != nil {
			return t.insertView(v, values)
		}
		return 0, fmt.Errorf("%w: no such table: %s", ErrNoTable, table)
	}
	if err := checkWritable(tab); err != nil {
		return 0, err
	}
	if tab.WithoutRowid {
		return t.insertWithoutRowid(tab, values, suppressTriggers)
	}
	if t.blocked[foldName(tab.Name)] {
		return 0, fmt.Errorf("%w: table %s has an index or trigger", ErrUnsupported, tab.Name)
	}
	n := len(tab.Columns)
	if len(values) > n {
		return 0, fmt.Errorf("%w: %d values for %d columns", ErrConstraint, len(values), n)
	}
	vals := t.rowValueBuffer(t.triggerDepth, n)
	copy(vals, values)
	for i := len(values); i < n; i++ {
		vals[i] = defaultValue(tab, i)
	}
	// rowidFromStatement reports that the statement supplied the rowid, so it can collide
	// with an existing row. A rowid this transaction assigns (next rowid cache, max+1 or
	// the sequence) cannot, because the write lock and the refreshed snapshot make those
	// authoritative, and checking them costs a b-tree descent per inserted row.
	rowidFromStatement := explicit
	if tab.RowidAlias >= 0 {
		a := vals[tab.RowidAlias]
		if !explicit && a.Kind == KindInt && a.Int != 0 {
			rowid = a.Int
			rowidFromStatement = true
		}
		vals[tab.RowidAlias] = Value{Kind: KindNull}
	}
	applyBaseAffinity(tab, vals)
	if err := computeGenerated(tab, rowid, vals); err != nil {
		return 0, err
	}
	applyGeneratedAffinity(tab, vals)
	if err := strictValues(tab, vals); err != nil {
		return 0, err
	}
	if rowid == 0 && !explicit {
		if tab.Autoincrement {
			max, err := t.w.maxRowid(tab.RootPage)
			if err != nil {
				return 0, err
			}
			_, seq, _, err := t.sequenceValue(tab.Name)
			if err != nil {
				return 0, err
			}
			if seq > max {
				max = seq
			}
			if max == math.MaxInt64 {
				return 0, fmt.Errorf("%w: rowid space exhausted", ErrConstraint)
			}
			rowid = max + 1
		} else if next, ok := t.nextRow[tab.RootPage]; ok {
			rowid = next
		} else {
			max, err := t.w.maxRowid(tab.RootPage)
			if err != nil {
				return 0, err
			}
			if max == math.MaxInt64 {
				return 0, fmt.Errorf("%w: rowid space exhausted", ErrConstraint)
			}
			rowid = max + 1
		}
	}
	if rowid >= t.nextRow[tab.RootPage] {
		t.nextRow[tab.RootPage] = rowid + 1
	}
	if err := checkConstraints(tab, rowid, vals, t.ignoreChecks); err != nil {
		return 0, err
	}
	if err := t.checkForeignKeys(tab, vals); err != nil {
		return 0, err
	}
	var newRow []Value
	hasTriggers := len(t.triggersByTable[key]) > 0
	if hasTriggers && !suppressTriggers {
		newRow = triggerRow(tab, rowid, vals)
		if err := t.fireTriggers("BEFORE", "INSERT", tab, nil, newRow, nil); err != nil {
			if err == errTriggerIgnore {
				return 0, nil
			}
			return 0, err
		}
	}
	if t.replace {
		if err := t.replaceConflicts(tab, rowid, vals); err != nil {
			return 0, err
		}
	}
	if err := t.preflightInsert(tab, rowid, vals, rowidFromStatement); err != nil {
		return 0, err
	}
	rec := t.w.recordBytes(tableRecordValues(tab, vals))
	cell, err := t.w.buildLeafCell(rowid, rec)
	if err != nil {
		return 0, err
	}
	if err := t.w.insertTable(tab.RootPage, rowid, cell); err != nil {
		return 0, err
	}
	if !t.skipIndex[key] {
		for _, idx := range t.indexesByTable[key] {
			if err := t.w.indexInsert(idx, tab, rowid, vals); err != nil {
				return 0, err
			}
		}
	}
	if err := t.addReturning(rowid, vals); err != nil {
		return 0, err
	}
	if tab.Autoincrement {
		if err := t.setSequence(tab.Name, rowid); err != nil {
			return 0, err
		}
	}
	if hasTriggers && !suppressTriggers {
		if err := t.fireTriggers("AFTER", "INSERT", tab, nil, newRow, nil); err != nil && err != errTriggerIgnore {
			return 0, err
		}
	}
	t.w.lastRowid = rowid
	t.noteFTSInsert(table, rowid)
	return rowid, nil
}

func (t *Tx) insertView(v *View, values []Value) (int64, error) {
	var names []string
	if len(v.Columns) > 0 {
		names = v.Columns
	} else {
		r, err := t.db.query(v.Text)
		if err != nil {
			return 0, err
		}
		names = append([]string(nil), r.Columns()...)
		r.Close()
		v.Columns = names
	}
	if len(values) > len(names) {
		return 0, fmt.Errorf("%w: %d values for %d view columns", ErrConstraint, len(values), len(names))
	}
	vals := make([]Value, len(names))
	for i := range vals {
		vals[i] = Null()
	}
	copy(vals, values)
	tab := viewAsTable(v)
	if len(t.triggersByTable[foldName(v.Name)]) == 0 {
		return 0, fmt.Errorf("%w: cannot modify view %s", ErrUnsupported, v.Name)
	}
	if err := t.fireTriggers("INSTEAD OF", "INSERT", tab, nil, triggerRow(tab, 0, vals), nil); err != nil {
		return 0, err
	}
	return 0, nil
}

// parseCreateTableName extracts the object name from a CREATE TABLE statement.
func parseCreateTableName(sql string) (name string, ifNotExists bool, err error) {
	i := skipSpace(sql, 0)
	if !hasWordAt(sql, i, "CREATE") {
		return "", false, fmt.Errorf("%w: not a CREATE TABLE statement", ErrSyntax)
	}
	i = skipSpace(sql, i+6)
	if hasWordAt(sql, i, "TEMP") || hasWordAt(sql, i, "TEMPORARY") {
		return "", false, fmt.Errorf("%w: temporary table", ErrUnsupported)
	}
	if !hasWordAt(sql, i, "TABLE") {
		return "", false, fmt.Errorf("%w: not a CREATE TABLE statement", ErrSyntax)
	}
	i = skipSpace(sql, i+5)
	if hasWordAt(sql, i, "IF") {
		i = skipSpace(sql, i+2)
		if !hasWordAt(sql, i, "NOT") {
			return "", false, fmt.Errorf("%w: expected NOT", ErrSyntax)
		}
		i = skipSpace(sql, i+3)
		if !hasWordAt(sql, i, "EXISTS") {
			return "", false, fmt.Errorf("%w: expected EXISTS", ErrSyntax)
		}
		i = skipSpace(sql, i+6)
		ifNotExists = true
	}
	name, i, err = scanName(sql, i)
	if err != nil {
		return "", false, err
	}
	return name, ifNotExists, nil
}

func skipSpace(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	return i
}

func hasWordAt(s string, i int, w string) bool {
	if i+len(w) > len(s) || !strings.EqualFold(s[i:i+len(w)], w) {
		return false
	}
	if i+len(w) == len(s) {
		return true
	}
	c := s[i+len(w)]
	return !(c == '_' || c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= 0x80)
}

func scanName(s string, i int) (string, int, error) {
	if i >= len(s) {
		return "", i, fmt.Errorf("%w: expected a name", ErrSyntax)
	}
	if s[i] == '"' || s[i] == '`' || s[i] == '\'' {
		q := s[i]
		i++
		var b strings.Builder
		for i < len(s) {
			if s[i] == q {
				if i+1 < len(s) && s[i+1] == q {
					b.WriteByte(q)
					i += 2
					continue
				}
				return b.String(), i + 1, nil
			}
			b.WriteByte(s[i])
			i++
		}
		return "", i, fmt.Errorf("%w: unterminated quoted name", ErrSyntax)
	}
	if s[i] == '[' {
		j := strings.IndexByte(s[i+1:], ']')
		if j < 0 {
			return "", i, fmt.Errorf("%w: unterminated bracketed name", ErrSyntax)
		}
		return s[i+1 : i+1+j], i + 1 + j + 1, nil
	}
	start := i
	for i < len(s) && (s[i] == '_' || s[i] >= '0' && s[i] <= '9' || s[i] >= 'A' && s[i] <= 'Z' || s[i] >= 'a' && s[i] <= 'z' || s[i] >= 0x80) {
		i++
	}
	if start == i {
		return "", i, fmt.Errorf("%w: expected a name", ErrSyntax)
	}
	return s[start:i], i, nil
}

// foldName is ASCII case folding, the rule SQLite uses for identifiers.
func foldName(s string) string {
	b := []byte(s)
	foldASCIIInPlace(b)
	return string(b)
}

// ---------------------------------------------------------------------------
// record encoding

// recordBytes encodes a row into a buffer owned by the write transaction. The
// result is valid until the next call, so callers that keep it must copy; the
// cell builders copy the payload, which is why they can use it directly.
func (w *writeTx) recordBytes(vals []Value) []byte {
	w.typeBuf = w.typeBuf[:0]
	w.bodyBuf = w.bodyBuf[:0]
	for _, v := range vals {
		switch v.Kind {
		case KindNull:
			w.typeBuf = appendVarint(w.typeBuf, 0)
		case KindInt:
			var st uint64
			st, w.bodyBuf = appendIntBody(w.bodyBuf, v.Int)
			w.typeBuf = appendVarint(w.typeBuf, st)
		case KindFloat:
			w.typeBuf = appendVarint(w.typeBuf, 7)
			var b [8]byte
			binary.BigEndian.PutUint64(b[:], math.Float64bits(v.Float))
			w.bodyBuf = append(w.bodyBuf, b[:]...)
		case KindText:
			w.typeBuf = appendVarint(w.typeBuf, uint64(13+2*len(v.Bytes)))
			w.bodyBuf = append(w.bodyBuf, v.Bytes...)
		case KindBlob:
			w.typeBuf = appendVarint(w.typeBuf, uint64(12+2*len(v.Bytes)))
			w.bodyBuf = append(w.bodyBuf, v.Bytes...)
		default:
			w.typeBuf = appendVarint(w.typeBuf, 0)
		}
	}
	hdrLen := 1 + len(w.typeBuf)
	for varintLen(uint64(hdrLen))+len(w.typeBuf) != hdrLen {
		hdrLen = varintLen(uint64(hdrLen)) + len(w.typeBuf)
	}
	w.recBuf = w.recBuf[:0]
	w.recBuf = appendVarint(w.recBuf, uint64(hdrLen))
	w.recBuf = append(w.recBuf, w.typeBuf...)
	w.recBuf = append(w.recBuf, w.bodyBuf...)
	return w.recBuf
}

func encodeRecord(vals []Value) []byte { return encodeRecordInto(nil, vals) }

// encodeRecordInto is encodeRecord appending to dst, so a hot path can reuse one
// buffer for the records it encodes and copies.
func encodeRecordInto(dst []byte, vals []Value) []byte {
	types := make([]byte, 0, len(vals)*2)
	body := make([]byte, 0, 64)
	for _, v := range vals {
		switch v.Kind {
		case KindNull:
			types = appendVarint(types, 0)
		case KindInt:
			var st uint64
			st, body = appendIntBody(body, v.Int)
			types = appendVarint(types, st)
		case KindFloat:
			types = appendVarint(types, 7)
			var b [8]byte
			binary.BigEndian.PutUint64(b[:], math.Float64bits(v.Float))
			body = append(body, b[:]...)
		case KindText:
			types = appendVarint(types, uint64(13+2*len(v.Bytes)))
			body = append(body, v.Bytes...)
		case KindBlob:
			types = appendVarint(types, uint64(12+2*len(v.Bytes)))
			body = append(body, v.Bytes...)
		default:
			types = appendVarint(types, 0)
		}
	}
	hdrLen := 1 + len(types)
	for varintLen(uint64(hdrLen))+len(types) != hdrLen {
		hdrLen = varintLen(uint64(hdrLen)) + len(types)
	}
	out := dst[:0]
	out = appendVarint(out, uint64(hdrLen))
	out = append(out, types...)
	out = append(out, body...)
	return out
}

func varintLen(v uint64) int {
	switch {
	case v <= 0x7f:
		return 1
	case v <= 0x3fff:
		return 2
	case v <= 0x1fffff:
		return 3
	case v <= 0xfffffff:
		return 4
	case v <= 0x7ffffffff:
		return 5
	case v <= 0x3ffffffffff:
		return 6
	case v <= 0x1ffffffffffff:
		return 7
	case v <= 0xffffffffffffff:
		return 8
	}
	return 9
}

// appendIntBody appends the body bytes of an integer to dst and returns its serial
// type. Writing into the caller's buffer is what keeps a per-value allocation out of
// the record encoder: encodeInt returns a slice, which the compiler cannot prove does
// not escape.
func appendIntBody(dst []byte, v int64) (uint64, []byte) {
	switch {
	case v == 0:
		return 8, dst
	case v == 1:
		return 9, dst
	case v >= -128 && v <= 127:
		return 1, append(dst, byte(v))
	case v >= -32768 && v <= 32767:
		var b [2]byte
		binary.BigEndian.PutUint16(b[:], uint16(v))
		return 2, append(dst, b[:]...)
	case v >= -8388608 && v <= 8388607:
		u := uint32(v)
		return 3, append(dst, byte(u>>16), byte(u>>8), byte(u))
	case v >= -2147483648 && v <= 2147483647:
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(v))
		return 4, append(dst, b[:]...)
	case v >= -140737488355328 && v <= 140737488355327:
		u := uint64(v)
		return 5, append(dst, byte(u>>40), byte(u>>32), byte(u>>24), byte(u>>16), byte(u>>8), byte(u))
	case v >= -36028797018963968 && v <= 36028797018963967:
		u := uint64(v)
		return 6, append(dst, byte(u>>48), byte(u>>40), byte(u>>32), byte(u>>24), byte(u>>16), byte(u>>8), byte(u))
	}
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(v))
	return 7, append(dst, b[:]...)
}

var _ = io.EOF

// scanTable visits rows in rowid order from the uncommitted pages of a
// transaction. The values alias a per-row buffer and must not be retained.
// scanTableReuse is scanTable with a value buffer reused across rows, for
// runQuery: the slice handed to fn is only valid until fn returns.
func (w *writeTx) scanTableReuse(t *Table, fn func(rowid int64, vals []Value) error) error {
	if t.WithoutRowid {
		return w.scanTable(t, fn)
	}
	if t.RootPage == 0 {
		return nil
	}
	buf := make([]Value, 0, len(t.Columns)+1)
	err := w.scanNodeInto(t.RootPage, &buf, func(rowid int64, stored []Value) error {
		vals, err := tableValuesFromStored(t, rowid, stored)
		if err != nil {
			return err
		}
		return fn(rowid, vals)
	})
	return err
}

func (w *writeTx) scanTable(t *Table, fn func(rowid int64, vals []Value) error) error {
	if t.WithoutRowid {
		// A WITHOUT ROWID table keeps its rows in the primary key b-tree, so the
		// same walk serves a transaction; there is no rowid to report.
		return w.scanWithoutRowidWrite(t, func(vals []Value) error { return fn(0, vals) })
	}
	if t.RootPage == 0 {
		return nil
	}
	// Each row gets its own slice: a caller may keep the row it is given, and a
	// shared buffer would make every kept row alias the last one. A scan that copies
	// the row it needs uses scanTableRangeInto instead.
	return w.scanNode(t.RootPage, func(rowid int64, stored []Value) error {
		vals, err := tableValuesFromStored(t, rowid, stored)
		if err != nil {
			return err
		}
		return fn(rowid, vals)
	})
}

// scanNodeInto is scanNode decoding each record into *buf, which is reused.
func (w *writeTx) scanNodeInto(pgno uint32, buf *[]Value, fn func(int64, []Value) error) error {
	p, err := w.loadPage(pgno)
	if err != nil {
		return err
	}
	if p.typ == pageInteriorTable {
		for _, c := range p.cells {
			if err := w.scanNodeInto(c.left, buf, fn); err != nil {
				return err
			}
		}
		return w.scanNodeInto(p.right, buf, fn)
	}
	for _, c := range p.cells {
		rowid, payload, err := w.decodeTxLeafCell(c.raw)
		if err != nil {
			return err
		}
		vals, err := DecodeRecordInto(*buf, payload)
		if err != nil {
			return err
		}
		*buf = vals[:0]
		if err := fn(rowid, vals); err != nil {
			return err
		}
	}
	return nil
}

func (w *writeTx) scanNode(pgno uint32, fn func(int64, []Value) error) error {
	p, err := w.loadPage(pgno)
	if err != nil {
		return err
	}
	if p.typ == pageInteriorTable {
		for _, c := range p.cells {
			if err := w.scanNode(c.left, fn); err != nil {
				return err
			}
		}
		return w.scanNode(p.right, fn)
	}
	for _, c := range p.cells {
		rowid, payload, err := w.decodeTxLeafCell(c.raw)
		if err != nil {
			return err
		}
		vals, err := DecodeRecord(payload)
		if err != nil {
			return err
		}
		if err := fn(rowid, vals); err != nil {
			return err
		}
	}
	return nil
}

func (w *writeTx) decodeTxLeafCell(raw []byte) (int64, []byte, error) {
	plen, n1, ok := decodeVarint(raw)
	if !ok {
		return 0, nil, corruptf("table cell: bad payload length")
	}
	rowid, n2, ok := decodeVarint(raw[n1:])
	if !ok {
		return 0, nil, corruptf("table cell: bad rowid")
	}
	local := w.db.localPayloadSize(int(plen), true)
	body := n1 + n2
	if body+local > len(raw) {
		return 0, nil, corruptf("table cell: local payload runs past cell")
	}
	out := make([]byte, int(plen))
	copy(out, raw[body:body+local])
	if local < int(plen) {
		if body+local+4 > len(raw) {
			return 0, nil, corruptf("table cell: truncated overflow pointer")
		}
		first := binary.BigEndian.Uint32(raw[body+local:])
		if err := w.readTxOverflow(first, out[local:]); err != nil {
			return 0, nil, err
		}
	}
	return int64(rowid), out, nil
}

func (w *writeTx) readTxOverflow(first uint32, dst []byte) error {
	next := first
	have := 0
	for have < len(dst) {
		if next == 0 {
			return corruptf("overflow chain ended after %d of %d bytes", have, len(dst))
		}
		page, err := w.page(next)
		if err != nil {
			return err
		}
		n := len(dst) - have
		if max := w.db.usable - 4; n > max {
			n = max
		}
		copy(dst[have:have+n], page[4:4+n])
		have += n
		next = binary.BigEndian.Uint32(page[0:4])
	}
	return nil
}

// Delete removes one row from a rowid table. It returns ErrNoRow when the row
// does not exist.
func (t *Tx) Delete(table string, rowid int64) error {
	if t.done {
		return ErrDone
	}
	return t.delete(table, rowid)
}

// Update replaces the values of an existing row. The rowid stays the same.
func (t *Tx) Update(table string, rowid int64, values ...Value) error {
	if t.done {
		return ErrDone
	}
	return t.update(table, rowid, values)
}

// Get reads one row by rowid from the transaction's uncommitted state.
func (t *Tx) Get(table string, rowid int64) ([]Value, bool, error) {
	if t.done {
		return nil, false, ErrDone
	}
	tab, ok := t.tables[foldName(table)]
	if !ok {
		return nil, false, fmt.Errorf("%w: %s", ErrNoTable, table)
	}
	return t.w.getRow(tab, rowid)
}

// Delete removes one row in its own transaction.
func (db *DB) Delete(table string, rowid int64) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if err := tx.Delete(table, rowid); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Update replaces one row in its own transaction.
func (db *DB) Update(table string, rowid int64, values ...Value) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if err := tx.Update(table, rowid, values...); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (t *Tx) delete(table string, rowid int64) error {
	return t.deleteRowInternal(table, rowid, false)
}

func (t *Tx) deleteRowInternal(table string, rowid int64, suppressTriggers bool) error {
	t.noteFTSWrite(table)
	t.noteFTSChange(table, rowid)
	tab, ok := t.tables[foldName(table)]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNoTable, table)
	}
	if tab.WithoutRowid {
		return fmt.Errorf("%w: WITHOUT ROWID table", ErrUnsupported)
	}
	if t.blocked[foldName(tab.Name)] {
		return fmt.Errorf("%w: table %s has an index or trigger", ErrUnsupported, tab.Name)
	}
	var oldRow []Value
	var oldVals []Value
	if len(t.indexesByTable[foldName(table)]) > 0 || !suppressTriggers || t.db.foreignKeys != 0 {
		vals, exists, err := t.w.getRow(tab, rowid)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: rowid %d", ErrNoRow, rowid)
		}
		oldVals = vals
		if !suppressTriggers {
			oldRow = triggerRow(tab, rowid, vals)
			if err := t.fireTriggers("BEFORE", "DELETE", tab, oldRow, nil, nil); err != nil {
				if err == errTriggerIgnore {
					return nil
				}
				return err
			}
		}
	}
	if err := t.addReturning(rowid, oldVals); err != nil {
		return err
	}
	if err := t.handleParentDelete(tab, rowid, oldVals); err != nil {
		return err
	}
	for _, idx := range t.indexesByTable[foldName(table)] {
		if err := t.w.indexDelete(idx, tab, rowid, oldVals); err != nil {
			return err
		}
	}
	if err := t.w.deleteRow(tab.RootPage, rowid, tab); err != nil {
		return err
	}
	if !suppressTriggers {
		if err := t.fireTriggers("AFTER", "DELETE", tab, oldRow, nil, nil); err != nil && err != errTriggerIgnore {
			return err
		}
	}
	return nil
}

func (t *Tx) update(table string, rowid int64, values []Value) error {
	return t.updateRow(table, rowid, rowid, values)
}

func (t *Tx) updateRow(table string, oldRowid, newRowid int64, values []Value) error {
	return t.updateRowKnown(table, oldRowid, newRowid, values, nil)
}

// updateRowKnown is updateRow with the row's current values already in hand,
// which saves reading and decoding the row again when the caller scanned it.
func (t *Tx) updateRowKnown(table string, oldRowid, newRowid int64, values []Value, known []Value) error {
	t.noteFTSWrite(table)
	// An update removes the old document and adds the new one. A delete or an update
	// rebuilds the index today, so the insert only records the rowid for the
	// postings-based path that docs/GAPS.md describes.
	t.noteFTSChange(table, oldRowid)
	t.noteFTSInsert(table, newRowid)
	tab, ok := t.tables[foldName(table)]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNoTable, table)
	}
	if tab.WithoutRowid {
		return fmt.Errorf("%w: WITHOUT ROWID table", ErrUnsupported)
	}
	if t.blocked[foldName(tab.Name)] {
		return fmt.Errorf("%w: table %s has an index or trigger", ErrUnsupported, tab.Name)
	}
	if len(values) > len(tab.Columns) {
		return fmt.Errorf("%w: %d values for %d columns", ErrConstraint, len(values), len(tab.Columns))
	}
	applyBaseAffinity(tab, values)
	if err := computeGenerated(tab, oldRowid, values); err != nil {
		return err
	}
	applyGeneratedAffinity(tab, values)
	if err := strictValues(tab, values); err != nil {
		return err
	}
	if err := checkConstraints(tab, newRowid, values, t.ignoreChecks); err != nil {
		return err
	}
	if err := t.checkForeignKeys(tab, values); err != nil {
		return err
	}
	oldVals := known
	if oldVals == nil {
		var exists bool
		var err error
		oldVals, exists, err = t.w.getRow(tab, oldRowid)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: rowid %d", ErrNoRow, oldRowid)
		}
	}
	var oldRow, newRow []Value
	var changed map[int]bool
	hasTriggers := len(t.triggersByTable[foldName(table)]) > 0
	if hasTriggers {
		oldRow = triggerRow(tab, oldRowid, oldVals)
		newRow = triggerRow(tab, newRowid, values)
		changed = changedColumns(tab, oldRow, newRow)
		if err := t.fireTriggers("BEFORE", "UPDATE", tab, oldRow, newRow, changed); err != nil {
			if err == errTriggerIgnore {
				return nil
			}
			return err
		}
	}
	if newRowid != oldRowid {
		if _, exists, err := t.w.getRow(tab, newRowid); err != nil {
			return err
		} else if exists {
			return fmt.Errorf("%w: rowid %d already exists", ErrConstraint, newRowid)
		}
	}
	key := foldName(table)
	anyIndexChanged := false
	for _, idx := range t.indexesByTable[key] {
		oldOK, err := idx.matches(tab, oldRowid, oldVals)
		if err != nil {
			return err
		}
		newOK, err := idx.matches(tab, newRowid, values)
		if err != nil {
			return err
		}
		changed := oldOK != newOK
		if !changed && oldOK {
			oldKey := idx.keyValues(tab, oldRowid, oldVals)
			newKey := idx.keyValues(tab, newRowid, values)
			changed = compareIndexKeysOrder(oldKey, newKey, idx.Desc, idx.Collations) != 0
		}
		if changed {
			if t.w.indexRebuild[idx] != nil {
				// Already scheduled for one rebuild at commit, so nothing to maintain
				// per row: this is what keeps a bulk update linear.
				continue
			}
			if t.w.indexMoves[idx] >= indexMoveLimit {
				// Many rows of one index changed in this transaction: one rebuild is
				// cheaper than moving every entry.
				if t.w.indexRebuild == nil {
					t.w.indexRebuild = make(map[*Index]*Table)
				}
				t.w.indexRebuild[idx] = tab
				continue
			}
			// Move the one entry: a single-row autocommit UPDATE used to rebuild the
			// whole index, which is linear in the table size. indexDelete schedules a
			// rebuild itself when the entry is a separator or its leaf would empty.
			if err := t.w.indexDelete(idx, tab, oldRowid, oldVals); err != nil {
				return err
			}
			if newOK {
				if err := t.w.indexInsert(idx, tab, newRowid, values); err != nil {
					return err
				}
			}
			t.w.indexMoves[idx]++
		}
	}
	// Replacing one leaf cell in place avoids a delete and an insert, each of
	// which repacks the page. Only a plain row change with no side effect
	// takes this path.
	if newRowid == oldRowid && len(t.triggersByTable[key]) == 0 && t.returningText == "" && !anyIndexChanged && !tab.Autoincrement {
		keyUnchanged := true
		if tab.RowidAlias >= 0 && tab.RowidAlias < len(values) {
			keyUnchanged = compareValues(oldVals[tab.RowidAlias], values[tab.RowidAlias]) == 0
		}
		for _, name := range tab.PKOrder {
			ci := columnIndex(tab, name)
			if ci < 0 || ci >= len(values) || ci >= len(oldVals) {
				continue
			}
			if compareValues(oldVals[ci], values[ci]) != 0 {
				keyUnchanged = false
			}
		}
		if keyUnchanged {
			rec := t.w.recordBytes(tableRecordValues(tab, values))
			cell, cerr := t.w.buildLeafCell(newRowid, rec)
			if cerr == nil {
				done, rerr := t.w.replaceLeafCell(tab.RootPage, newRowid, cell)
				if rerr != nil {
					return rerr
				}
				if done {
					return nil
				}
			}
		}
	}
	if err := t.w.deleteRow(tab.RootPage, oldRowid, tab); err != nil {
		return err
	}
	t.skipIndex[key] = true
	t.suppressReturning = true
	_, err := t.insertRow(table, newRowid, values, true, true)
	t.suppressReturning = false
	delete(t.skipIndex, key)
	if err != nil {
		return err
	}
	if err := t.handleParentUpdate(tab, oldRowid, oldVals, newRowid, values); err != nil {
		return err
	}
	if err := t.addReturning(newRowid, values); err != nil {
		return err
	}
	if tab.Autoincrement {
		if err := t.setSequence(tab.Name, newRowid); err != nil {
			return err
		}
	}
	if hasTriggers {
		if err := t.fireTriggers("AFTER", "UPDATE", tab, oldRow, newRow, changed); err != nil && err != errTriggerIgnore {
			return err
		}
	}
	return nil
}

func validStrictType(typ string) bool {
	switch strings.ToUpper(strings.TrimSpace(typ)) {
	case "INT", "INTEGER", "REAL", "TEXT", "BLOB", "ANY":
		return true
	}
	return false
}

// applyBaseAffinity converts the non-generated values to their column
// affinity, which is what SQLite does when a value is written to a column.
// applyBaseAffinity converts one row's base columns to their declared affinities,
// using the per-column decisions prepareExprs computed for the table.
func applyBaseAffinity(tab *Table, vals []Value) {
	affs := tab.affinities
	for i := 0; i < len(affs) && i < len(vals); i++ {
		if tab.genCols[i] {
			continue
		}
		if a := affs[i]; a != affNone && a != affBlob {
			vals[i] = applyAffinityValue(vals[i], a)
		}
	}
}

// applyGeneratedAffinity converts computed generated values.
func applyGeneratedAffinity(tab *Table, vals []Value) {
	if !tab.hasGenerated {
		return
	}
	for i := range tab.Columns {
		if i >= len(vals) || tab.Columns[i].Generated == "" {
			continue
		}
		a := columnAffinity(&tab.Columns[i])
		if a == affNone || a == affBlob {
			continue
		}
		vals[i] = applyAffinityValue(vals[i], a)
	}
}

func computeGenerated(tab *Table, rowid int64, vals []Value) error {
	if !tab.hasGenerated {
		return nil
	}
	for i, c := range tab.Columns {
		if c.Generated == "" {
			continue
		}
		var e qexpr
		if tab.genExprs != nil {
			e = tab.genExprs[i]
		}
		if e == nil {
			var err error
			e, err = parseExprText(c.Generated)
			if err != nil {
				return err
			}
			if err := resolveExpr(e, tab); err != nil {
				return err
			}
		}
		v, err := e.eval(rowid, vals)
		if err != nil {
			return err
		}
		vals[i] = v
	}
	return nil
}

func checkConstraints(tab *Table, rowid int64, vals []Value, ignoreChecks bool) error {
	for _, i := range tab.notNullCols {
		if i >= len(vals) || vals[i].Kind == KindNull {
			c := &tab.Columns[i]
			return fmt.Errorf("%w: NOT NULL constraint failed: %s.%s", ErrConstraint, tab.Name, c.Name)
		}
	}
	if ignoreChecks {
		return nil
	}
	if tab.checkExprs != nil {
		for i, e := range tab.checkExprs {
			v, err := e.eval(rowid, vals)
			if err != nil {
				return err
			}
			if v.Kind != KindNull && !truth(v) {
				return fmt.Errorf("%w: CHECK constraint failed: %s", ErrConstraint, tab.Checks[i])
			}
		}
		return nil
	}
	for _, text := range tab.Checks {
		e, err := parseExprText(text)
		if err != nil {
			return err
		}
		if err := resolveExpr(e, tab); err != nil {
			return err
		}
		v, err := e.eval(rowid, vals)
		if err != nil {
			return err
		}
		if v.Kind != KindNull && !truth(v) {
			return fmt.Errorf("%w: CHECK constraint failed: %s", ErrConstraint, text)
		}
	}
	return nil
}

// strictKind is the type a STRICT table's column accepts, decided once per column
// instead of upper-casing the declared type for every row.
type strictKind uint8

const (
	strictNone strictKind = iota
	strictAnyType
	strictInteger
	strictRealT
	strictTextT
	strictBlobT
)

func strictKindOf(typ string) strictKind {
	switch strings.ToUpper(strings.TrimSpace(typ)) {
	case "INT", "INTEGER":
		return strictInteger
	case "REAL":
		return strictRealT
	case "TEXT":
		return strictTextT
	case "BLOB":
		return strictBlobT
	case "ANY":
		return strictAnyType
	}
	return strictNone
}

func strictValues(tab *Table, vals []Value) error {
	if !tab.Strict {
		return nil
	}
	for i, k := range tab.strictKinds {
		if i == tab.RowidAlias || i >= len(vals) || tab.genCols[i] || k == strictNone {
			continue
		}
		v := vals[i]
		if v.Kind == KindNull {
			if tab.Columns[i].NotNull {
				return fmt.Errorf("%w: NOT NULL constraint failed: %s.%s", ErrConstraint, tab.Name, tab.Columns[i].Name)
			}
			continue
		}
		ok := true
		switch k {
		case strictInteger:
			ok = v.Kind == KindInt
		case strictRealT:
			ok = v.Kind == KindInt || v.Kind == KindFloat
		case strictTextT:
			ok = v.Kind == KindText
		case strictBlobT:
			ok = v.Kind == KindBlob
		}
		if !ok {
			return fmt.Errorf("%w: cannot store %s value in %s column %s.%s", ErrConstraint, v.Kind,
				strings.ToUpper(strings.TrimSpace(tab.Columns[i].Type)), tab.Name, tab.Columns[i].Name)
		}
	}
	return nil
}

func (w *writeTx) deleteRow(root uint32, rowid int64, tab *Table) error {
	found, empty, _, err := w.deleteNode(root, rowid)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: rowid %d", ErrNoRow, rowid)
	}
	if empty {
		p := &wpPage{pgno: root, hdrOff: 0, typ: pageLeafTable}
		if root == 1 {
			p.hdrOff = headerSize
		}
		return w.storePage(p)
	}
	return w.collapseEmptyRoot(root)
}

// collapseEmptyRoot replaces a root that a delete left as an interior page with no cells
// by the single child it points at. SQLite never leaves an interior page empty, and the C
// library reads such a root as corruption, so a delete that empties the last leaf under
// the root has to pull the child up.
func (w *writeTx) collapseEmptyRoot(root uint32) error {
	p, err := w.loadPage(root)
	if err != nil {
		return err
	}
	if p.typ != pageInteriorTable || len(p.cells) > 0 || p.right == 0 {
		return nil
	}
	child := p.right
	buf, err := w.page(child)
	if err != nil {
		return err
	}
	// Take a copy, because the write below may be into a page that is still the child.
	copied := append([]byte(nil), buf...)
	ho := 0
	if root == 1 {
		ho = headerSize
	}
	dst, err := w.mutate(root)
	if err != nil {
		return err
	}
	copy(dst[ho:], copied[:len(copied)-ho])
	delete(w.parsed, root)
	w.dirty[root] = true
	if child != root {
		if err := w.freePage(child); err != nil {
			return err
		}
		delete(w.parsed, child)
	}
	return nil
}

// deleteNode removes rowid from one subtree. It reports whether the row was
// found, whether the subtree is now empty, and the subtree's largest rowid.
func (w *writeTx) deleteNode(pgno uint32, rowid int64) (found, empty bool, maxKey int64, err error) {
	p, err := w.loadPage(pgno)
	if err != nil {
		return false, false, 0, err
	}
	if p.typ == pageLeafTable {
		i := sort.Search(len(p.cells), func(i int) bool { return p.cells[i].key >= rowid })
		if i >= len(p.cells) || p.cells[i].key != rowid {
			return false, false, 0, nil
		}
		if err := w.freeLeafOverflow(p.cells[i].raw); err != nil {
			return false, false, 0, err
		}
		p.used -= len(p.cells[i].raw)
		p.cells = append(p.cells[:i], p.cells[i+1:]...)
		if len(p.cells) == 0 {
			return true, true, 0, nil
		}
		if err := w.storePage(p); err != nil {
			return false, false, 0, err
		}
		return true, false, p.cells[len(p.cells)-1].key, nil
	}
	i := sort.Search(len(p.cells), func(i int) bool { return p.cells[i].key >= rowid })
	child := p.right
	if i < len(p.cells) {
		child = p.cells[i].left
	}
	found, childEmpty, childMax, err := w.deleteNode(child, rowid)
	if err != nil || !found {
		return found, false, 0, err
	}
	if childEmpty {
		if i < len(p.cells) {
			p.used -= len(p.cells[i].raw)
			p.cells = append(p.cells[:i], p.cells[i+1:]...)
		} else {
			n := len(p.cells)
			if n > 0 {
				p.right = p.cells[n-1].left
				p.used -= len(p.cells[n-1].raw)
				p.cells = p.cells[:n-1]
			} else {
				p.right = 0
			}
		}
		if err := w.freePage(child); err != nil {
			return false, false, 0, err
		}
	} else if i < len(p.cells) {
		oldLen := len(p.cells[i].raw)
		p.cells[i] = newInteriorCell(p.cells[i].left, childMax)
		p.used += len(p.cells[i].raw) - oldLen
	}
	if len(p.cells) == 0 && p.right == 0 {
		return true, true, 0, nil
	}
	if err := w.storePage(p); err != nil {
		return false, false, 0, err
	}
	maxKey, err = w.subtreeMax(pgno)
	if err != nil {
		return false, false, 0, err
	}
	return true, false, maxKey, nil
}

func (w *writeTx) subtreeMax(pgno uint32) (int64, error) {
	for depth := 0; depth < maxBtreeDepth; depth++ {
		p, err := w.loadPage(pgno)
		if err != nil {
			return 0, err
		}
		if p.typ == pageLeafTable {
			if len(p.cells) == 0 {
				return 0, nil
			}
			return p.cells[len(p.cells)-1].key, nil
		}
		if p.right != 0 {
			pgno = p.right
			continue
		}
		if len(p.cells) == 0 {
			return 0, nil
		}
		pgno = p.cells[len(p.cells)-1].left
	}
	return 0, corruptf("table rooted at page %d is too deep", pgno)
}

func (w *writeTx) freeLeafOverflow(raw []byte) error {
	plen, n1, ok := decodeVarint(raw)
	if !ok {
		return corruptf("table cell: bad payload length")
	}
	_, n2, ok := decodeVarint(raw[n1:])
	if !ok {
		return corruptf("table cell: bad rowid")
	}
	local := w.db.localPayloadSize(int(plen), true)
	body := n1 + n2
	if local >= int(plen) {
		return nil
	}
	if body+local+4 > len(raw) {
		return corruptf("table cell: truncated overflow pointer")
	}
	next := binary.BigEndian.Uint32(raw[body+local:])
	for next != 0 {
		page, err := w.page(next)
		if err != nil {
			return err
		}
		after := binary.BigEndian.Uint32(page[0:4])
		if err := w.freePage(next); err != nil {
			return err
		}
		next = after
	}
	return nil
}

// decodeTxLeafCellInto is decodeTxLeafCell writing the payload into dst's
// backing array when it is large enough, so a point statement can reuse one
// payload buffer instead of allocating for every execution.
func (w *writeTx) decodeTxLeafCellInto(raw []byte, dst []byte) (int64, []byte, []byte, error) {
	plen, n1, ok := decodeVarint(raw)
	if !ok {
		return 0, nil, dst, corruptf("table cell: bad payload length")
	}
	rowid, n2, ok := decodeVarint(raw[n1:])
	if !ok {
		return 0, nil, dst, corruptf("table cell: bad rowid")
	}
	if plen > 1<<30-1 {
		return 0, nil, dst, corruptf("table cell: payload length %d is too large", plen)
	}
	local := w.db.localPayloadSize(int(plen), true)
	body := n1 + n2
	if body+local > len(raw) {
		return 0, nil, dst, corruptf("table cell: local payload runs past cell")
	}
	var out []byte
	if cap(dst) >= int(plen) {
		out = dst[:int(plen)]
	} else {
		out = make([]byte, int(plen))
	}
	copy(out, raw[body:body+local])
	if local < int(plen) {
		if body+local+4 > len(raw) {
			return 0, nil, dst, corruptf("table cell: truncated overflow pointer")
		}
		first := binary.BigEndian.Uint32(raw[body+local:])
		if err := w.readTxOverflow(first, out[local:]); err != nil {
			return 0, nil, dst, err
		}
	}
	return int64(rowid), out, out, nil
}

// lookupRowidInto reads one row by rowid from the transaction's pages,
// reusing valBuf and payloadBuf. It is the single-row fast path for UPDATE
// WHERE rowid=?, which avoids building a scan callback on every execution.
func (w *writeTx) lookupRowidInto(tab *Table, rowid int64, valBuf *[]Value, payloadBuf *[]byte) ([]Value, bool, error) {
	if tab.RootPage == 0 {
		return nil, false, nil
	}
	pgno := tab.RootPage
	for depth := 0; depth < maxBtreeDepth; depth++ {
		p, err := w.loadPage(pgno)
		if err != nil {
			return nil, false, err
		}
		i := sort.Search(len(p.cells), func(i int) bool { return p.cells[i].key >= rowid })
		if p.typ == pageInteriorTable {
			if i < len(p.cells) {
				pgno = p.cells[i].left
			} else {
				pgno = p.right
			}
			continue
		}
		if i >= len(p.cells) || p.cells[i].key != rowid {
			return nil, false, nil
		}
		_, payload, next, err := w.decodeTxLeafCellInto(p.cells[i].raw, *payloadBuf)
		if err != nil {
			return nil, false, err
		}
		*payloadBuf = next
		stored, err := DecodeRecordInto(*valBuf, payload)
		if err != nil {
			return nil, false, err
		}
		*valBuf = stored
		vals, err := tableValuesFromStored(tab, rowid, stored)
		if err != nil {
			return nil, false, err
		}
		return vals, true, nil
	}
	return nil, false, corruptf("table rooted at page %d is too deep", tab.RootPage)
}

// getRow reads a row in declared column order with generated columns computed.
func (w *writeTx) getRow(tab *Table, rowid int64) ([]Value, bool, error) {
	vals, ok, err := w.getStoredRow(tab.RootPage, rowid)
	if err != nil || !ok {
		return nil, ok, err
	}
	return rowValuesForTable(tab, rowid, vals)
}

func (w *writeTx) getStoredRow(root uint32, rowid int64) ([]Value, bool, error) {
	pgno := root
	for depth := 0; depth < maxBtreeDepth; depth++ {
		p, err := w.loadPage(pgno)
		if err != nil {
			return nil, false, err
		}
		if p.typ == pageInteriorTable {
			i := sort.Search(len(p.cells), func(i int) bool { return p.cells[i].key >= rowid })
			if i < len(p.cells) {
				pgno = p.cells[i].left
			} else {
				pgno = p.right
			}
			continue
		}
		i := sort.Search(len(p.cells), func(i int) bool { return p.cells[i].key >= rowid })
		if i >= len(p.cells) || p.cells[i].key != rowid {
			return nil, false, nil
		}
		_, payload, err := w.decodeTxLeafCell(p.cells[i].raw)
		if err != nil {
			return nil, false, err
		}
		vals, err := DecodeRecord(payload)
		if err != nil {
			return nil, false, err
		}
		return vals, true, nil
	}
	return nil, false, corruptf("table rooted at page %d is too deep", root)
}

func (t *Tx) totalResetDeferFK() {
	if t.db != nil && t.db.pragmaValues != nil {
		t.db.setPragmaDirect("defer_foreign_keys", 0)
	}
}

// refreshForWrite reloads the header and WAL state before a write transaction.
// Another connection may have committed since this handle was opened.
// refreshStamp records the file state of the last refresh, so a read that
// cannot see another connection's write skips the work.
type refreshStamp struct {
	size, mod       int64
	wal             bool
	walSize, walMod int64
}

// fileStamp reads the main and WAL file state.
func (db *DB) fileStamp() (refreshStamp, error) {
	var st refreshStamp
	info, err := db.f.Stat()
	if err != nil {
		return st, err
	}
	st.size = info.Size()
	st.mod = info.ModTime().UnixNano()
	winfo, werr := os.Stat(db.path + "-wal")
	if werr == nil {
		st.wal = true
		st.walSize = winfo.Size()
		st.walMod = winfo.ModTime().UnixNano()
	}
	return st, nil
}

// stampUnchanged reports whether the files still look the way the last refresh
// left them. A coarse file timestamp cannot be trusted on its own, so a
// rollback-journal database also compares the header change counter.
func (db *DB) stampUnchanged() bool {
	stamp, err := db.fileStamp()
	if err != nil || !db.refreshValid || stamp != db.refreshStamp {
		return false
	}
	if stamp.wal {
		return true
	}
	if db.f == nil {
		return true
	}
	var b [28]byte
	if _, err := db.f.ReadAt(b[:], 0); err != nil {
		return false
	}
	return binary.BigEndian.Uint32(b[24:28]) == db.hdr.FileChangeCounter
}

func (db *DB) refreshForWrite() error {
	if db.path == "" || db.f == nil {
		return nil
	}
	if db.stampUnchanged() {
		return nil
	}
	return db.doRefresh()
}

// refreshForWriteForce refreshes even when the file stamp is unchanged. A
// statement that must observe another connection's commit (PRAGMA
// data_version) uses this, because a coarse file timestamp can hide a write.
func (db *DB) refreshForWriteForce() error {
	if db.path == "" || db.f == nil {
		return nil
	}
	db.refreshMu.Lock()
	defer db.refreshMu.Unlock()
	return db.doRefresh()
}

func (db *DB) doRefresh() error {
	w, _, err := readWAL(db.path, db.pageSize)
	if err != nil {
		return err
	}
	if db.wal != nil {
		db.wal.close()
		db.wal = nil
	}
	var h Header
	pageSize := db.pageSize
	gotWAL := false
	if w != nil {
		page1 := make([]byte, w.sz)
		if ok, err := w.readPage(1, page1); err != nil {
			w.close()
			return err
		} else if ok && len(page1) >= headerSize && string(page1[:magicSize]) == "SQLite format 3\x00" {
			h, err = parseHeader(page1[:headerSize])
			if err != nil {
				w.close()
				return err
			}
			pageSize = w.sz
			gotWAL = true
		}
	}
	if !gotWAL {
		buf := make([]byte, headerSize)
		if _, err := db.f.ReadAt(buf, 0); err != nil {
			if w != nil {
				w.close()
			}
			return err
		}
		h, err = parseHeader(buf)
		if err != nil {
			if w != nil {
				w.close()
			}
			return err
		}
	}
	if pageSize != 0 && h.PageSize != pageSize {
		if w != nil {
			w.close()
		}
		return fmt.Errorf("%s: inconsistent page sizes %d and %d", db.path, h.PageSize, pageSize)
	}
	db.hdr = h
	db.pageSize = h.PageSize
	db.usable = h.PageSize - h.Reserved
	st, err := db.f.Stat()
	if err != nil {
		if w != nil {
			w.close()
		}
		return err
	}
	db.filePages = int(st.Size()) / h.PageSize
	if w != nil {
		if int(w.nPage) > db.filePages {
			db.filePages = int(w.nPage)
		}
		db.wal = w
		db.walCheckpointed = nil
	}
	db.size = int64(db.filePages) * int64(h.PageSize)
	db.cache.clear()
	// The pages published by this handle's own commits describe the file as it was before
	// the other connection wrote, so the refreshed state starts a generation of its own.
	if db.gens != nil {
		db.gens.startFresh()
	}
	// This handle is current as of the writable-open generation it saw.
	db.refreshGen = db.pathLock.writerGeneration()
	// A checkpoint leaves a zero length log behind, and the file is still in
	// write-ahead log mode, so an empty log stays attached instead of reporting no
	// log at all.
	if db.wal == nil && h.WriteVersion == 2 && db.path != "" && db.writable {
		db.wal = &walLog{pages: make(map[uint32]int64), sz: h.PageSize, nPage: uint32(db.filePages), big: true}
		db.walCheckpointed = nil
	}
	if stamp, err := db.fileStamp(); err == nil {
		db.refreshStamp = stamp
		db.refreshValid = true
	}
	return nil
}

// scanTableRange walks the rows of t whose rowid lies between lo and hi. The
// interior keys are child maximums, so children below lo are skipped and the
// walk stops once a page cannot hold a key in range.
// scanTableRange walks the rows whose rowid lies in r. Each row is decoded into a
// slice of its own, because the caller may keep it.
func (w *writeTx) scanTableRange(t *Table, r rowidRangeSpec, fn func(rowid int64, vals []Value) error) error {
	return w.scanTableRangeInto(t, r, nil, fn)
}

// scanTableRangeInto is scanTableRange decoding each row into *buf when buf is not
// nil, which lets a caller that copies the row it needs avoid an allocation per row.
func (w *writeTx) scanTableRangeInto(t *Table, r rowidRangeSpec, buf *[]Value, fn func(rowid int64, vals []Value) error) error {
	if t.WithoutRowid {
		// No rowid bound can apply, so the range is the whole table and the
		// caller's WHERE decides.
		return w.scanTable(t, fn)
	}
	if t.RootPage == 0 || r.empty() {
		return nil
	}
	return w.scanTableRangeWalk(t.RootPage, t, r, buf, fn)
}

// scanTableRangeWalk is the recursive helper for scanTableRangeInto. Keeping it a
// method rather than a closure avoids allocating the closure environment on every
// statement, which was a large part of a point UPDATE's cost.
func (w *writeTx) scanTableRangeWalk(pgno uint32, t *Table, r rowidRangeSpec, buf *[]Value, fn func(rowid int64, vals []Value) error) error {
	p, err := w.loadPage(pgno)
	if err != nil {
		return err
	}
	if p.typ == pageInteriorTable {
		for i, c := range p.cells {
			// The left child of cell i holds keys up to and including
			// c.key. Once a previous key reaches the upper bound, this
			// child and every later one start above the range.
			if r.hasHi && i > 0 && p.cells[i-1].key >= r.hi {
				return nil
			}
			if r.hasLo && c.key < r.lo {
				continue
			}
			if err := w.scanTableRangeWalk(c.left, t, r, buf, fn); err != nil {
				return err
			}
		}
		if r.hasHi && len(p.cells) > 0 && p.cells[len(p.cells)-1].key >= r.hi {
			return nil
		}
		return w.scanTableRangeWalk(p.right, t, r, buf, fn)
	}
	for _, c := range p.cells {
		if r.hasLo && (c.key < r.lo || c.key == r.lo && !r.loInc) {
			continue
		}
		if r.hasHi && (c.key > r.hi || c.key == r.hi && !r.hiInc) {
			return nil
		}
		rowid, payload, err := w.decodeTxLeafCell(c.raw)
		if err != nil {
			return err
		}
		var stored []Value
		if buf != nil {
			if stored, err = DecodeRecordInto(*buf, payload); err != nil {
				return err
			}
			*buf = stored
		} else if stored, err = DecodeRecord(payload); err != nil {
			return err
		}
		vals, err := tableValuesFromStored(t, rowid, stored)
		if err != nil {
			return err
		}
		if err := fn(rowid, vals); err != nil {
			return err
		}
	}
	return nil
}

// leafCellOverflows reports whether a table leaf cell spills its payload into
// overflow pages.
func (w *writeTx) leafCellOverflows(raw []byte) bool {
	plen, _, ok := decodeVarint(raw)
	if !ok {
		return true
	}
	local := w.db.localPayloadSize(int(plen), true)
	return local < int(plen)
}

// replaceLeafCell writes a new cell for rowid into its leaf page. It rewrites
// the bytes in place when the payload keeps both its size and its location,
// and otherwise swaps the cell and repacks the page once. It reports whether
// the row was found.
func (w *writeTx) replaceLeafCell(root uint32, rowid int64, cell wpCell) (bool, error) {
	pgno := root
	for depth := 0; depth < maxBtreeDepth; depth++ {
		p, err := w.loadPage(pgno)
		if err != nil {
			return false, err
		}
		if p.typ == pageLeafTable {
			i := sort.Search(len(p.cells), func(i int) bool { return p.cells[i].key >= rowid })
			if i >= len(p.cells) || p.cells[i].key != rowid {
				return false, nil
			}
			old := p.cells[i]
			inPlace := len(old.raw) == len(cell.raw) && !w.leafCellOverflows(old.raw) && !w.leafCellOverflows(cell.raw)
			if inPlace {
				buf, err := w.mutate(pgno)
				if err != nil {
					return false, err
				}
				ph, err := parsePageHeader(buf, pgno)
				if err != nil {
					return false, err
				}
				off, err := cellOffset(buf, ph, i)
				if err != nil {
					return false, err
				}
				copy(buf[off:off+len(cell.raw)], cell.raw)
				// The parsed page cache holds copies of the cell bytes, so it
				// must see the new cell as well.
				p.cells[i] = cell
				return true, nil
			}
			p.cells[i] = cell
			p.used += len(cell.raw) - len(old.raw)
			if !p.fits(w.db.usable) {
				// The page would overflow: let the caller delete and insert,
				// which splits the page when it has to.
				p.cells[i] = old
				p.used -= len(cell.raw) - len(old.raw)
				return false, nil
			}
			if err := w.freeLeafOverflow(old.raw); err != nil {
				p.cells[i] = old
				p.used -= len(cell.raw) - len(old.raw)
				return false, err
			}
			// The buffer is rebuilt once, when it is needed or at commit.
			w.deferStore(p)
			return true, nil
		}
		if p.typ != pageInteriorTable {
			return false, fmt.Errorf("%w: page %d is a %s page", ErrUnsupported, pgno, p.typ)
		}
		n := len(p.cells)
		pos := sort.Search(n, func(i int) bool { return p.cells[i].key >= rowid })
		var child uint32
		if pos < n {
			child = p.cells[pos].left
		} else {
			child = p.right
		}
		if child == 0 {
			return false, corruptf("interior page %d points at page 0", pgno)
		}
		pgno = child
	}
	return false, corruptf("b-tree deeper than %d levels", maxBtreeDepth)
}

// pageCopyBytes counts the cell bytes storePage copies, so a test can show that
// appending to a page copies only the new cell.
var pageCopyBytes int64
