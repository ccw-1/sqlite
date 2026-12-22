package sqlite

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"os"
	"sort"
	"time"
)

type walWriter struct {
	sync     bool
	f        *os.File
	path     string
	pageSize int
	big      bool
	salt     [8]byte
	s1, s2   uint32
	start    int64
	end      int64
}

func newWALWriter(db *DB) (*walWriter, error) {
	path := db.path + "-wal"
	// The log on disk may be longer than the view this handle remembers, because another
	// connection appended and committed meanwhile. Truncating to the remembered offset
	// would delete those committed frames, so the log's real length decides: a longer log
	// is adopted as it stands, and only a log that is not longer can be started afresh.
	if st, err := os.Stat(path); err == nil && db.wal != nil && st.Size() > db.wal.end {
		if log, ok, err := readWAL(db.path, db.pageSize); err == nil && ok && log != nil {
			db.wal.close()
			db.wal = log
		}
	}
	// An empty log (a checkpoint truncated the file) needs a fresh header, so it
	// takes the create path below.
	if db.wal != nil && db.wal.end > 0 {
		if db.wal.sz != db.pageSize {
			return nil, fmt.Errorf("%w: WAL page size %d does not match database %d", ErrCorrupt, db.wal.sz, db.pageSize)
		}
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			return nil, err
		}
		w := &walWriter{
			f:        f,
			path:     path,
			pageSize: db.pageSize,
			big:      db.wal.big,
			salt:     db.wal.salt,
			s1:       db.wal.s1,
			s2:       db.wal.s2,
			start:    db.wal.end,
			end:      db.wal.end,
			sync:     db.synchronous != 0,
		}
		if err := f.Truncate(w.start); err != nil {
			f.Close()
			return nil, err
		}
		if _, err := f.Seek(w.start, 0); err != nil {
			f.Close()
			return nil, err
		}
		return w, nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	w := &walWriter{
		f:        f,
		path:     path,
		pageSize: db.pageSize,
		big:      true,
		start:    walHeaderSize,
		end:      walHeaderSize,
		sync:     db.synchronous != 0,
	}
	if _, err := rand.Read(w.salt[:]); err != nil {
		now := time.Now().UnixNano()
		binary.BigEndian.PutUint32(w.salt[0:4], uint32(now))
		binary.BigEndian.PutUint32(w.salt[4:8], uint32(now>>32))
	}
	hdr := make([]byte, walHeaderSize)
	binary.BigEndian.PutUint32(hdr[0:4], walMagic|1)
	binary.BigEndian.PutUint32(hdr[4:8], walVersion)
	binary.BigEndian.PutUint32(hdr[8:12], uint32(db.pageSize))
	binary.BigEndian.PutUint32(hdr[12:16], 0)
	copy(hdr[16:24], w.salt[:])
	w.s1, w.s2 = walChecksum(true, hdr[:24], 0, 0)
	binary.BigEndian.PutUint32(hdr[24:28], w.s1)
	binary.BigEndian.PutUint32(hdr[28:32], w.s2)
	if _, err := f.Write(hdr); err != nil {
		f.Close()
		return nil, err
	}
	if w.sync {
		if err := f.Sync(); err != nil {
			f.Close()
			return nil, err
		}
	}
	return w, nil
}

func (w *walWriter) append(pages map[uint32][]byte, pageCount uint32) error {
	var order []uint32
	for pgno := range pages {
		if pgno != 1 {
			order = append(order, pgno)
		}
	}
	sort.Slice(order, func(i, j int) bool { return order[i] < order[j] })
	order = append(order, 1)
	frame := make([]byte, walFrameHdr+w.pageSize)
	for i, pgno := range order {
		page := pages[pgno]
		if len(page) != w.pageSize {
			return fmt.Errorf("WAL page %d has %d bytes, want %d", pgno, len(page), w.pageSize)
		}
		binary.BigEndian.PutUint32(frame[0:4], pgno)
		nTruncate := uint32(0)
		if i == len(order)-1 {
			nTruncate = pageCount
		}
		binary.BigEndian.PutUint32(frame[4:8], nTruncate)
		copy(frame[8:16], w.salt[:])
		s1, s2 := walChecksum(w.big, frame[0:8], w.s1, w.s2)
		s1, s2 = walChecksum(w.big, page, s1, s2)
		w.s1, w.s2 = s1, s2
		binary.BigEndian.PutUint32(frame[16:20], s1)
		binary.BigEndian.PutUint32(frame[20:24], s2)
		copy(frame[walFrameHdr:], page)
		if _, err := w.f.Write(frame); err != nil {
			return err
		}
		w.end += int64(len(frame))
	}
	if w.sync {
		return w.f.Sync()
	}
	return nil
}

func (w *walWriter) close() {
	if w != nil && w.f != nil {
		w.f.Close()
		w.f = nil
	}
}

func (w *walWriter) truncateStart() error {
	if w == nil || w.f == nil {
		return nil
	}
	if err := w.f.Truncate(w.start); err != nil {
		return err
	}
	if w.sync {
		return w.f.Sync()
	}
	return nil
}

func refreshWAL(db *DB) error {
	db.wal.close()
	w, _, err := readWAL(db.path, db.pageSize)
	if err != nil {
		return err
	}
	db.wal = w
	db.walCheckpointed = nil
	if w != nil {
		if int(w.nPage) > db.filePages {
			db.filePages = int(w.nPage)
		}
		db.size = int64(db.filePages) * int64(db.pageSize)
	}
	db.cache.clear()
	return nil
}
