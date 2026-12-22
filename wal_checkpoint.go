package sqlite

import (
	"fmt"
	"os"
)

// Checkpoint copies every committed page from the write-ahead log into the
// main database file, truncates the main file to the committed page count,
// and removes the WAL and shared-memory file. It is a no-op when the database
// has no WAL.
func (db *DB) Checkpoint() error {
	if !db.mu.TryLock() {
		return ErrBusy
	}
	defer db.mu.Unlock()
	return db.checkpointLocked()
}

// CheckpointInfo runs a WAL checkpoint and reports the PRAGMA wal_checkpoint
// columns: busy, log frames and checkpointed frames. A database without a WAL
// reports the SQLite sentinel -1, -1.
func (db *DB) CheckpointInfo() (busy, log, checkpointed int64, err error) {
	if !db.mu.TryLock() {
		return 1, 0, 0, nil
	}
	defer db.mu.Unlock()
	if db.wal == nil {
		return 0, -1, -1, nil
	}
	log = int64(walFrames(db.wal))
	err = db.checkpointLocked()
	if err == ErrBusy || err == ErrLocked {
		return 1, log, 0, nil
	}
	if err != nil {
		return 0, log, 0, err
	}
	return 0, log, log, nil
}

// CheckpointPages copies up to n WAL pages into the main file without
// removing the WAL. A negative n copies every page not copied yet. The return
// value is the number of pages still waiting for a later checkpoint.
func (db *DB) CheckpointPages(n int) (int, error) {
	if !db.mu.TryLock() {
		return 0, ErrBusy
	}
	defer db.mu.Unlock()
	return db.checkpointPagesLocked(n)
}

func (db *DB) checkpointPagesLocked(n int) (int, error) {
	if db.wal == nil {
		return 0, nil
	}
	if db.f == nil || !db.writable {
		return 0, ErrReadOnly
	}
	if db.checkpointGate && db.pathLock.hasSnapshots() {
		return 0, ErrLocked
	}
	var pl *pathLock
	if db.pathLock != nil {
		if !db.pathLock.mu.TryLock() {
			return 0, ErrLocked
		}
		pl = db.pathLock
	}
	if err := lockFile(db.f, true); err != nil {
		if pl != nil {
			pl.mu.Unlock()
		}
		return 0, err
	}
	releaseSHM, err := db.lockSHMForCheckpointDB()
	if err != nil {
		_ = unlockFile(db.f)
		if pl != nil {
			pl.mu.Unlock()
		}
		return 0, err
	}
	defer func() {
		releaseSHM()
		_ = unlockFile(db.f)
		if pl != nil {
			pl.mu.Unlock()
		}
	}()
	return db.checkpointPagesNoLock(n)
}

func (db *DB) checkpointPagesNoLock(n int) (int, error) {
	w := db.wal
	if w == nil {
		return 0, nil
	}
	if db.walCheckpointed == nil {
		db.walCheckpointed = make(map[uint32]bool)
	}
	if n < 0 {
		n = len(w.pages)
	}
	page := make([]byte, db.pageSize)
	copied := 0
	for pgno, off := range w.pages {
		if copied >= n {
			break
		}
		if db.walCheckpointed[pgno] {
			continue
		}
		if _, err := w.f.ReadAt(page, off); err != nil {
			return 0, err
		}
		if _, err := db.f.WriteAt(page, (int64(pgno)-1)*int64(db.pageSize)); err != nil {
			return 0, err
		}
		db.walCheckpointed[pgno] = true
		copied++
	}
	if copied > 0 {
		if err := db.f.Sync(); err != nil {
			return 0, err
		}
	}
	remaining := 0
	for pgno := range w.pages {
		if !db.walCheckpointed[pgno] {
			remaining++
		}
	}
	if remaining == 0 {
		db.walCheckpointed = nil
		if err := db.checkpointNoLock(); err != nil {
			return 0, err
		}
	}
	return remaining, nil
}

func (db *DB) checkpointLocked() error {
	if db.wal == nil {
		return nil
	}
	if db.f == nil || !db.writable {
		return ErrReadOnly
	}
	var pl *pathLock
	if db.pathLock != nil {
		if !db.pathLock.mu.TryLock() {
			return ErrLocked
		}
		pl = db.pathLock
	}
	if err := lockFile(db.f, true); err != nil {
		if pl != nil {
			pl.mu.Unlock()
		}
		return err
	}
	releaseSHM, err := db.lockSHMForCheckpointDB()
	if err != nil {
		_ = unlockFile(db.f)
		if pl != nil {
			pl.mu.Unlock()
		}
		return err
	}
	defer func() {
		releaseSHM()
		_ = unlockFile(db.f)
		if pl != nil {
			pl.mu.Unlock()
		}
	}()
	return db.checkpointNoLock()
}

// checkpointNoLock runs with db.mu and the file write lock held.
func (db *DB) checkpointNoLock() error {
	w := db.wal
	if w == nil {
		return nil
	}
	if db.checkpointGate && db.pathLock.hasSnapshots() {
		return ErrLocked
	}
	// The salt and checksum byte order of the log that is about to go, so the empty
	// wal-index written afterwards describes the same log generation.
	var salt [2]uint32
	bigEnd := true
	if raw, err := os.ReadFile(db.path + "-wal"); err == nil && len(raw) >= 24 {
		salt = shmSaltU32(raw[16:24])
		bigEnd = raw[0]&1 != 0
	}
	hadSHM := db.shmExists()
	page := make([]byte, db.pageSize)
	for pgno, off := range w.pages {
		if _, err := w.f.ReadAt(page, off); err != nil {
			return err
		}
		if _, err := db.f.WriteAt(page, (int64(pgno)-1)*int64(db.pageSize)); err != nil {
			return err
		}
	}
	if err := db.f.Truncate(int64(w.nPage) * int64(db.pageSize)); err != nil {
		return err
	}
	if err := db.f.Sync(); err != nil {
		return err
	}
	w.close()
	db.wal = nil
	db.walCheckpointed = nil
	db.filePages = int(w.nPage)
	db.hdr.PageCount = w.nPage
	db.size = int64(db.filePages) * int64(db.pageSize)
	db.cache.clear()
	if err := db.trimCheckpointTail(); err != nil {
		return err
	}
	removeWALIndexFile(db.path)
	// The log's handle was read only, so the file is truncated by path. It stays in
	// place, empty: the C library keeps a zero length -wal after a checkpoint, and
	// the next write starts a new log with its own header.
	if err := os.Truncate(db.path+"-wal", 0); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("checkpoint: truncate WAL: %w", err)
	}
	db.wal = &walLog{pages: make(map[uint32]int64), sz: db.pageSize, nPage: uint32(db.filePages), big: true}
	db.walCheckpointed = nil
	if hadSHM || db.sharedWAL {
		// A C connection may still have the region mapped, so the empty wal-index is written
		// in place rather than unlinked. The caller holds every shm lock.
		db.publishEmptyWALIndex(db.sharedWAL, salt, bigEnd)
	}
	return nil
}

// trimCheckpointTail drops free pages at the end of the main file after a
// checkpoint. The caller holds db.mu, the file lock and the path lock, so it
// builds the small write transaction directly instead of calling Begin.
func (db *DB) trimCheckpointTail() error {
	pages := make(map[uint32][]byte)
	parsed := make(map[uint32]*wpPage)
	parsedIndex := make(map[uint32]*wpIndexPage)
	w := &writeTx{
		db:          db,
		pages:       pages,
		parsed:      parsed,
		parsedIndex: parsedIndex,
		dirty:       make(map[uint32]bool),
		isNew:       make(map[uint32]bool),
		original:    make(map[uint32][]byte),
		freed:       make(map[uint32]bool),
		next:        uint32(db.filePages + 1),
		startSize:   uint32(db.filePages),
		hdr:         db.hdr,
	}
	if err := w.trimFreeTail(); err != nil {
		return err
	}
	if w.trimTo == 0 {
		return nil
	}
	if _, err := w.mutate(1); err != nil {
		return err
	}
	w.hdr.PageCount = w.next - 1
	return w.commit()
}

func (db *DB) SetWALAutoCheckpoint(frames int) {
	if frames < 0 {
		frames = 0
	}
	db.walAutoCheckpoint = frames
}

func walFrames(w *walLog) int {
	if w == nil || w.end <= walHeaderSize {
		return 0
	}
	return int((w.end - walHeaderSize) / int64(walFrameHdr+w.sz))
}
