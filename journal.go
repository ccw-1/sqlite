package sqlite

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// SQLite rollback journal format (pager.c):
//
//	header 8-byte magic, 4-byte record count (-1 means "count from the file
//	       size"), 4-byte checksum seed, 4-byte database size in pages,
//	       4-byte sector size, 4-byte page size, padded to the sector size
//	record 4-byte page number, page image, optional 4-byte checksum
//
// SQLite always stores a 4-byte checksum after every record, so a journal this
// package writes does too, with a random non-zero seed. A journal with a zero
// seed and no trailer is not valid for the C library, which would read the next
// record's page number as the checksum and not roll anything back. The reader
// below still accepts that older form, so a journal left by an earlier version
// of this package is recovered.
const journalMagic = 0xd9d505f920a163d7

const journalHeaderSize = 28

type journalRecord struct {
	pgno uint32
	page []byte
}

// discardJournal removes a journal that cannot be hot, then syncs the directory so
// the removal itself survives a crash.
func discardJournal(jpath string) error {
	if err := os.Remove(jpath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDir(filepath.Dir(jpath))
}

// syncDir flushes a directory's metadata, so a created or removed journal is durable.
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return nil
	}
	defer f.Close()
	// A file system that cannot sync a directory says so with EINVAL or ENOTSUP; any other
	// failure means the entry may not be durable, and the caller must know.
	if err := f.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) {
		return err
	}
	return nil
}

// recoverJournalWithLock replays a hot journal only while this process holds the exclusive
// lock on the database file, waiting briefly for a writer that holds it. Replaying another
// process's in-flight journal would undo a transaction it is committing.
func recoverJournalWithLock(path string, f *os.File) error {
	jpath := path + "-journal"
	if _, err := os.Stat(jpath); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	deadline := time.Now().Add(5 * time.Second)
	delay := time.Millisecond
	for {
		err := lockFile(f, true)
		if err == nil {
			break
		}
		if !errors.Is(err, ErrLocked) || !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(delay)
		if delay < 10*time.Millisecond {
			delay *= 2
		}
	}
	defer unlockFile(f)
	return recoverJournalFile(path, f)
}

// recoverJournal replays a hot rollback journal next to path and removes it. It is the
// unlocked form, for a caller that already has exclusive access.
func recoverJournal(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return recoverJournalFile(path, f)
}

// recoverJournalFile is recoverJournal writing through dbf, the descriptor whose exclusive
// lock the caller holds.
// A missing journal is not an error. A journal with an unusable header is
// reported instead of being ignored, because reading the database without
// undoing the journal could expose a half-written transaction.
func recoverJournalFile(path string, dbf *os.File) error {
	jpath := path + "-journal"
	j, err := os.Open(jpath)
	if err != nil {
		return err
	}
	defer j.Close()
	st, err := j.Stat()
	if err != nil {
		return err
	}
	if st.Size() == 0 {
		return nil
	}
	if st.Size() < journalHeaderSize {
		// A crash during the journal write leaves a header that never became hot, and
		// no database page is written before the journal is durable, so the database
		// is intact and the fragment is discarded instead of blocking every open.
		return discardJournal(jpath)
	}
	hdr := make([]byte, journalHeaderSize)
	if _, err := io.ReadFull(j, hdr); err != nil {
		return err
	}
	if binary.BigEndian.Uint64(hdr[0:8]) == 0 {
		return nil
	}
	if binary.BigEndian.Uint64(hdr[0:8]) != journalMagic {
		return fmt.Errorf("%s: %w: bad rollback journal magic", jpath, ErrCorrupt)
	}
	nrec := int64(int32(binary.BigEndian.Uint32(hdr[8:12])))
	cksumInit := binary.BigEndian.Uint32(hdr[12:16])
	dbPages := int64(binary.BigEndian.Uint32(hdr[16:20]))
	sector := int64(binary.BigEndian.Uint32(hdr[20:24]))
	pageSize := int64(binary.BigEndian.Uint32(hdr[24:28]))
	if sector < 32 || sector > 65536 || sector&(sector-1) != 0 {
		sector = 512
	}
	if pageSize == 0 {
		// Very old journals omit the page size. Read it from the database.
		// Read through the caller's descriptor when there is one: closing a second
		// descriptor on the file would drop the exclusive lock the caller holds.
		one := make([]byte, 18)
		if dbf != nil {
			_, _ = dbf.ReadAt(one, 0)
		} else {
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			_, _ = io.ReadFull(f, one)
			f.Close()
		}
		if len(one) == 18 {
			pageSize = int64(binary.BigEndian.Uint16(one[16:18]))
			if pageSize == 1 {
				pageSize = 65536
			}
		}
	}
	if pageSize < minPageSize || pageSize > maxPageSize || pageSize&(pageSize-1) != 0 {
		return fmt.Errorf("%s: %w: bad journal page size %d", jpath, ErrCorrupt, pageSize)
	}
	recSize := int64(4 + pageSize)
	if cksumInit != 0 {
		recSize += 4
	}
	if nrec < 0 {
		nrec = (st.Size() - sector) / recSize
	}
	if nrec < 0 {
		return fmt.Errorf("%s: %w: bad journal record count %d", jpath, ErrCorrupt, nrec)
	}
	if dbf == nil {
		var err error
		if dbf, err = os.OpenFile(path, os.O_RDWR, 0); err != nil {
			return err
		}
		defer dbf.Close()
	}
	buf := make([]byte, recSize)
	// A journal holds one segment per sync: a header, its records, and the next header at
	// the next sector boundary. The database pages a later segment covers can already have
	// been written, so every segment is replayed.
	off := sector
replay:
	for segment := 0; ; segment++ {
		if _, err := j.Seek(off, io.SeekStart); err != nil {
			return err
		}
		for i := int64(0); i < nrec; i++ {
			if _, err := io.ReadFull(j, buf); err != nil {
				if segment > 0 {
					break replay
				}
				// A record cut short by a crash cannot belong to a hot journal: the file
				// was synced before any database page was written, so the pages this
				// journal holds were never needed. The complete records replayed above are
				// still correct, and the remnant is discarded.
				// Flush the pages replayed above before dropping the remnant.
				if rerr := dbf.Sync(); rerr != nil {
					return rerr
				}
				// The descriptor belongs to the caller when it was passed in, so only the
				// journal is closed here.
				j.Close()
				return discardJournal(jpath)
			}
			pgno := binary.BigEndian.Uint32(buf[0:4])
			if pgno == 0 {
				return fmt.Errorf("%s: %w: journal record %d has page 0", jpath, ErrCorrupt, i)
			}
			page := buf[4 : 4+pageSize]
			if cksumInit != 0 {
				want := binary.BigEndian.Uint32(buf[4+pageSize:])
				if got := journalChecksum(cksumInit, page); got != want {
					// A record that does not match its checksum was torn by a crash while the
					// journal was being written. SQLite ends the playback there and keeps what
					// it restored before, which is what this does.
					break replay
				}
			}
			if _, err := dbf.WriteAt(page, (int64(pgno)-1)*pageSize); err != nil {
				return err
			}
		}
		// The next segment's header starts at the next sector boundary.
		next := off + nrec*recSize
		next = (next + sector - 1) / sector * sector
		if next+journalHeaderSize > st.Size() {
			break
		}
		nextHdr := make([]byte, journalHeaderSize)
		if _, err := j.ReadAt(nextHdr, next); err != nil {
			break
		}
		if binary.BigEndian.Uint64(nextHdr[0:8]) != journalMagic {
			break
		}
		nrec = int64(int32(binary.BigEndian.Uint32(nextHdr[8:12])))
		off = next + sector
		if nrec < 0 {
			nrec = (st.Size() - off) / recSize
		}
	}
	if dbPages > 0 {
		if err := dbf.Truncate(dbPages * pageSize); err != nil {
			return err
		}
	}
	if err := dbf.Sync(); err != nil {
		return err
	}
	if err := j.Close(); err != nil {
		return err
	}
	if err := os.Remove(jpath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// journalChecksum is SQLite's pager_cksum: the seed plus every 200th byte,
// starting pageSize-200.
func journalChecksum(seed uint32, page []byte) uint32 {
	c := seed
	for i := len(page) - 200; i > 0; i -= 200 {
		c += uint32(page[i])
	}
	return c
}

// writeJournal writes a complete journal for the given original page images.
// It returns after the journal is durable, before any database page changes.
func writeJournal(path string, pageSize int, dbPages int64, records []journalRecord, sync bool) error {
	if len(records) == 0 {
		return nil
	}
	jpath := path + "-journal"
	f, err := os.OpenFile(jpath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(jpath)
		}
	}()
	sector := 512
	hdr := make([]byte, sector)
	binary.BigEndian.PutUint64(hdr[0:8], journalMagic)
	binary.BigEndian.PutUint32(hdr[8:12], uint32(len(records)))
	var seedBytes [4]byte
	if _, err := rand.Read(seedBytes[:]); err != nil {
		return err
	}
	seed := binary.BigEndian.Uint32(seedBytes[:]) | 1
	binary.BigEndian.PutUint32(hdr[12:16], seed)
	binary.BigEndian.PutUint32(hdr[16:20], uint32(dbPages))
	binary.BigEndian.PutUint32(hdr[20:24], uint32(sector))
	binary.BigEndian.PutUint32(hdr[24:28], uint32(pageSize))
	if _, err := f.Write(hdr); err != nil {
		return err
	}
	rec := make([]byte, 4+pageSize+4)
	for _, r := range records {
		binary.BigEndian.PutUint32(rec[0:4], r.pgno)
		copy(rec[4:], r.page)
		binary.BigEndian.PutUint32(rec[4+pageSize:], journalChecksum(seed, r.page))
		if _, err := f.Write(rec); err != nil {
			return err
		}
	}
	if sync {
		if err := f.Sync(); err != nil {
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	ok = true
	return nil
}

func finishJournal(path, mode string, limit int64) error {
	jpath := path + "-journal"
	switch strings.ToLower(mode) {
	case "truncate":
		f, err := os.OpenFile(jpath, os.O_RDWR, 0o644)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		defer f.Close()
		return f.Truncate(0)
	case "persist":
		f, err := os.OpenFile(jpath, os.O_RDWR, 0o644)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		defer f.Close()
		if _, err = f.WriteAt(make([]byte, 8), 0); err != nil {
			return err
		}
		if limit >= 0 {
			return f.Truncate(limit)
		}
	default:
		// delete, memory, and wal: a WAL database writes a journal only for the small
		// rollback-style commit that trims the file after a checkpoint, and that
		// journal must not outlive the commit.
		if err := os.Remove(jpath); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
