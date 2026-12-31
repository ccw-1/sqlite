package sqlite

import (
	"encoding/binary"
	"os"
)

// publishWALIndex makes the frames this engine just appended visible through the C library's
// wal-index, taking the write lock for the update.
func (db *DB) publishWALIndex() {
	if db.path == "" {
		return
	}
	var f *os.File
	var err error
	if db.pathLock != nil {
		f, err = db.pathLock.acquireSHMFile(db.path, true)
		if err != nil {
			return
		}
		defer db.pathLock.releaseSHMFile()
	} else {
		f, err = openSHMFile(db.path+"-shm", true)
		if err != nil {
			return
		}
		defer f.Close()
	}
	if err := lockSHMByte(f, 0, true); err != nil {
		return
	}
	defer unlockSHMByte(f, 0)
	db.publishWALIndexToFile(f)
}

// publishWALIndexToFile writes the region through f, which must already hold the write lock.
//
// The update follows the library's ordering: the page map and hash first, then the second header
// copy, a barrier, then the first copy. A reader that catches the two copies disagreeing retries
// under the write lock, which is what the checksum is for. Read marks and the checkpoint block
// belong to readers and are left alone.
//
// It is best effort. A region this engine does not understand is left to the C library's own
// recovery.
func (db *DB) publishWALIndexToFile(f *os.File) {
	if db.path == "" || db.wal == nil || db.pageSize == 0 {
		return
	}
	wal, err := os.ReadFile(db.path + "-wal")
	if err != nil {
		return
	}
	h, frames, err := walIndexForWAL(wal, db.pageSize)
	if err != nil {
		return
	}
	st, err := f.Stat()
	if err != nil {
		return
	}
	var region []byte
	fresh := false
	if st.Size() <= 3 {
		// A new region, or the three-byte marker the C library leaves when it initialises one.
		fresh = true
	} else if st.Size() >= walIndexPageSize {
		raw := make([]byte, st.Size())
		if _, err := f.ReadAt(raw, 0); err != nil {
			return
		}
		old, _, err := parseWALIndex(raw)
		if err != nil {
			// An empty region is a checkpoint, not a malformed one. The log has a new salt
			// after the checkpoint, so the region is rebuilt for the new generation.
			oh, herr := parseWALIndexHeader(raw)
			if herr != nil || oh.MXFrame != 0 || h.MXFrame == 0 {
				return
			}
			fresh = true
		} else {
			if old.MXFrame > h.MXFrame {
				return
			}
			if old.Salt != h.Salt || old.MXFrame == 0 {
				// A new log generation after a checkpoint: rebuild the region. The reset
				// protocol has already excluded readers, and a C connection that has the
				// region mapped sees the new header.
				fresh = true
			} else {
				if old.MXFrame == h.MXFrame {
					return
				}
				region, err = updateWALIndex(raw, wal, db.pageSize)
				if err != nil {
					return
				}
			}
		}
	} else {
		return
	}
	if fresh {
		region, err = buildWALIndex(h, frames)
		if err != nil {
			return
		}
	}
	if err := f.Truncate(int64(len(region))); err != nil {
		return
	}
	// Page map and hash first, then the second header copy, a barrier, then the first.
	if _, err := f.WriteAt(region[136:], 136); err != nil {
		return
	}
	if fresh {
		if _, err := f.WriteAt(region[96:136], 96); err != nil {
			return
		}
	}
	if _, err := f.WriteAt(region[48:96], 48); err != nil {
		return
	}
	// The barrier between the two header copies is the order of these write calls: the
	// region is a shared page cache view, so a reader sees them in the order they were
	// issued. The C library does not sync the wal-index at all, because recovery rebuilds
	// it from the log, and an fsync here cost two disk flushes per commit.
	if _, err := f.WriteAt(region[0:48], 0); err != nil {
		return
	}
}

// publishEmptyWALIndex updates the region after a checkpoint truncated the log, keeping the same
// inode so a C connection that has it mapped sees the empty log. The caller holds the shm locks.
func (db *DB) publishEmptyWALIndex(create bool, salt [2]uint32, bigEnd bool) {
	if db.path == "" {
		return
	}
	var f *os.File
	var err error
	if db.pathLock != nil {
		f, err = db.pathLock.acquireSHMFileForCheckpoint(db.path, create)
		if err != nil {
			return
		}
		defer db.pathLock.releaseSHMFileForCheckpoint()
	} else {
		f, err = openSHMFile(db.path+"-shm", create)
		if err != nil {
			return
		}
		defer f.Close()
	}
	st, err := f.Stat()
	if err != nil {
		return
	}
	if st.Size() >= 136 {
		raw := make([]byte, 136)
		if _, err := f.ReadAt(raw, 0); err == nil {
			if h, err := parseWALIndexHeader(raw); err == nil {
				salt, bigEnd = h.Salt, h.BigEndCksum
			}
		}
	}
	region := buildEmptyWALIndex(uint32(db.pageSize), uint32(db.filePages), salt, bigEnd)
	if err := f.Truncate(int64(len(region))); err != nil {
		return
	}
	if _, err := f.WriteAt(region[96:], 96); err != nil {
		return
	}
	if _, err := f.WriteAt(region[48:96], 48); err != nil {
		return
	}
	_ = f.Sync()
	if _, err := f.WriteAt(region[0:48], 0); err != nil {
		return
	}
	_ = f.Sync()
}

// buildEmptyWALIndex builds a region for a log with no frames, which is what a checkpoint leaves
// behind. Readers then take their pages from the database file.
func buildEmptyWALIndex(pageSize, nPage uint32, salt [2]uint32, bigEnd bool) []byte {
	raw := make([]byte, walIndexPageSize)
	put32 := func(off int, v uint32) { binary.NativeEndian.PutUint32(raw[off:off+4], v) }
	writeWALIndexHeader(raw, walIndexHeader{
		Version: walIndexVersion, IsInit: true, BigEndCksum: bigEnd, PageSize: pageSize,
		NPage: nPage, Salt: salt,
	})
	put32(96, 0)
	put32(100, 0)
	put32(104, 0)
	for i := 2; i < 8; i++ {
		put32(100+4*i, 0xffffffff)
	}
	put32(128, 0)
	put32(132, 0)
	return raw
}

// shmSaltU32 reads the salt bytes the way the wal-index stores them.
func shmSaltU32(b []byte) [2]uint32 {
	return [2]uint32{binary.NativeEndian.Uint32(b[0:4]), binary.NativeEndian.Uint32(b[4:8])}
}
