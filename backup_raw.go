package sqlite

import (
	"fmt"
	"os"
	"path/filepath"
)

// PageBackup copies database pages to a new file. Step copies a page range;
// Step(-1) copies all remaining pages. Call Finish to publish the file and
// release the source read lock.
type PageBackup struct {
	src      *DB
	path     string
	tmp      *os.File
	tmpName  string
	next     uint32
	total    uint32
	pageSize int
	locked   bool
	done     bool
	lease    *readLease
}

// NewPageBackup opens a page-image backup from db to path.
func (db *DB) NewPageBackup(path string) (*PageBackup, error) {
	if db.path == "" {
		return nil, fmt.Errorf("%w: backup requires a database file", ErrUnsupported)
	}
	src, err := filepath.Abs(db.path)
	if err != nil {
		src = db.path
	}
	dst, err := filepath.Abs(path)
	if err != nil {
		dst = path
	}
	if src == dst {
		return nil, fmt.Errorf("%w: backup destination is the source", ErrExists)
	}
	if db.tx != nil || db.sqlTx != nil {
		return nil, ErrBusy
	}
	if err := db.refreshForWrite(); err != nil {
		return nil, err
	}
	lease1, err := db.readLock()
	if err != nil {
		return nil, err
	}
	total := db.hdr.PageCount
	if total == 0 {
		total = uint32(db.filePages)
	}
	if total == 0 {
		db.readUnlock(lease1)
		return nil, fmt.Errorf("%w: empty database", ErrCorrupt)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".sqlite-pagebackup-*")
	if err != nil {
		db.readUnlock(lease1)
		return nil, err
	}
	if err := prepareDBFile(tmp.Name()); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		db.readUnlock(lease1)
		return nil, err
	}
	return &PageBackup{
		src: db, path: dst, tmp: tmp, tmpName: tmp.Name(),
		total: total, pageSize: db.pageSize, locked: true, lease: lease1,
	}, nil
}

// Remaining reports the number of pages not copied yet.
func (b *PageBackup) Remaining() int {
	if b == nil || b.done {
		return 0
	}
	return int(b.total - b.next)
}

// Step copies up to n pages. A negative n copies all remaining pages. The
// boolean result reports whether the copy is complete.
func (b *PageBackup) Step(n int) (bool, error) {
	if b == nil || b.done {
		return true, ErrDone
	}
	remaining := int(b.total - b.next)
	if n < 0 || n > remaining {
		n = remaining
	}
	for i := 0; i < n; i++ {
		pgno := b.next + 1
		// Step holds the source read lock for its lifetime, and WriteAt copies the
		// bytes, so the page is read in place without a second lock or a copy.
		page, err := b.src.pageView(pgno)
		if err != nil {
			return false, err
		}
		if _, err := b.tmp.WriteAt(page, int64(pgno-1)*int64(b.pageSize)); err != nil {
			return false, err
		}
		b.next++
	}
	return b.next >= b.total, nil
}

// Finish publishes the page image and releases the source lock.
func (b *PageBackup) Finish() error {
	if b == nil || b.done {
		return ErrDone
	}
	b.done = true
	if b.locked {
		b.locked = false
		b.src.readUnlock(b.lease)
	}
	defer func() {
		if b.tmp != nil {
			b.tmp.Close()
		}
	}()
	if b.next != b.total {
		os.Remove(b.tmpName)
		return fmt.Errorf("%w: backup incomplete", ErrBusy)
	}
	if err := b.tmp.Truncate(int64(b.total) * int64(b.pageSize)); err != nil {
		os.Remove(b.tmpName)
		return err
	}
	if err := b.tmp.Sync(); err != nil {
		os.Remove(b.tmpName)
		return err
	}
	if err := b.tmp.Close(); err != nil {
		os.Remove(b.tmpName)
		return err
	}
	b.tmp = nil
	for _, suffix := range []string{"", "-journal", "-wal", "-shm", "-wal.idx"} {
		_ = os.Remove(b.path + suffix)
	}
	if err := os.Rename(b.tmpName, b.path); err != nil {
		os.Remove(b.tmpName)
		return err
	}
	return nil
}

// Close discards an unfinished backup.
func (b *PageBackup) Close() error {
	if b == nil || b.done {
		return nil
	}
	b.done = true
	if b.locked {
		b.locked = false
		b.src.readUnlock(b.lease)
	}
	if b.tmp != nil {
		b.tmp.Close()
		b.tmp = nil
	}
	return os.Remove(b.tmpName)
}
