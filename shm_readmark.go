package sqlite

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
)

// The reader side of the wal-index read-mark protocol.
//
// A reader may only use frames up to a mark it holds. It picks the read mark closest to the
// header's mxFrame without exceeding it, takes a shared lock on that mark's byte, and then checks
// that neither the header nor the mark changed before it trusts the snapshot. A checkpointer may
// only backfill frames at or below every mark in use, so a held mark is what keeps the frames the
// reader needs in the log.

const (
	shmReadMarkCount = 5 // aReadMark[0] is the always-zero sentinel
	shmReadMarkBase  = 100
	shmBackfillAt    = 96
)

// shmReadMark is a held read mark. slot is the aReadMark index (1..4) and lock is the byte index
// of its shared lock (3+slot).
type shmReadMark struct {
	f        *os.File
	slot     int
	frame    uint32
	minFrame uint32
}

// shmState is the part of the region a reader needs before taking a mark.
type shmState struct {
	hdr      walIndexHeader
	raw      [48]byte
	marks    [shmReadMarkCount]uint32
	backfill uint32
}

func readSHMState(f *os.File) (shmState, error) {
	var st shmState
	buf := make([]byte, walIndexHeaderSize)
	if _, err := f.ReadAt(buf, 0); err != nil && err != io.EOF {
		return st, err
	}
	h, err := parseWALIndexHeader(buf)
	if err != nil {
		return st, err
	}
	copy(st.raw[:], buf[:48])
	st.hdr = h
	st.backfill = binary.NativeEndian.Uint32(buf[shmBackfillAt : shmBackfillAt+4])
	for i := 0; i < shmReadMarkCount; i++ {
		st.marks[i] = binary.NativeEndian.Uint32(buf[shmReadMarkBase+4*i : shmReadMarkBase+4*i+4])
	}
	return st, nil
}

// acquireSHMReadMark takes a read mark for the current mxFrame, retrying while a concurrent writer
// or checkpointer changes the header or the mark. The caller must release it.
func acquireSHMReadMark(f *os.File) (*shmReadMark, error) {
	for attempt := 0; attempt < 100; attempt++ {
		st, err := readSHMState(f)
		if err != nil {
			return nil, err
		}
		mxFrame := st.hdr.MXFrame
		if mxFrame == 0 {
			return nil, fmt.Errorf("wal-index: no frames to pin")
		}
		// Pick the mark closest to mxFrame without exceeding it. mark 0 is the zero sentinel.
		var mxReadMark uint32
		mxI := 0
		for i := 1; i < shmReadMarkCount; i++ {
			m := st.marks[i]
			if mxReadMark <= m && m <= mxFrame {
				mxReadMark, mxI = m, i
			}
		}
		if mxReadMark < mxFrame || mxI == 0 {
			// No mark at the current end of the log: take an unused one and set it.
			for i := 1; i < shmReadMarkCount; i++ {
				if err := lockSHMByte(f, 3+i, true); err != nil {
					if err == ErrLocked {
						continue
					}
					return nil, err
				}
				var b [4]byte
				binary.NativeEndian.PutUint32(b[:], mxFrame)
				if _, err := f.WriteAt(b[:], int64(shmReadMarkBase+4*i)); err != nil {
					unlockSHMByte(f, 3+i)
					return nil, err
				}
				if err := unlockSHMByte(f, 3+i); err != nil {
					return nil, err
				}
				mxReadMark, mxI = mxFrame, i
				break
			}
		}
		if mxI == 0 {
			return nil, ErrLocked
		}
		// Hold the mark shared, then check that nothing moved while it was taken.
		if err := lockSHMByte(f, 3+mxI, false); err != nil {
			if err == ErrLocked {
				continue
			}
			return nil, err
		}
		after, err := readSHMState(f)
		if err != nil {
			unlockSHMByte(f, 3+mxI)
			return nil, err
		}
		if after.marks[mxI] != mxReadMark || !bytes.Equal(after.raw[:], st.raw[:]) {
			unlockSHMByte(f, 3+mxI)
			continue
		}
		return &shmReadMark{f: f, slot: mxI, frame: mxReadMark, minFrame: after.backfill + 1}, nil
	}
	return nil, fmt.Errorf("wal-index: the read mark kept moving")
}

// release drops the shared lock. The mark stays in the region, as the C library's marks do.
func (m *shmReadMark) release() error {
	if m == nil || m.f == nil || m.slot == 0 {
		return nil
	}
	err := unlockSHMByte(m.f, 3+m.slot)
	m.f = nil
	return err
}

// lockSHMForCheckpoint excludes every C user of the region for the duration of a checkpoint. The
// caller holds the whole-file lock, which excludes this engine's readers and writers; the C library
// does not take that lock in WAL mode, so its readers and writers are excluded here instead. If any
// shm lock is busy, the checkpoint must wait: a reader may still need frames in the log.
//
// A missing -shm means no C user, and the caller proceeds without a lock.
func lockSHMForCheckpoint(path string) (func(), error) {
	f, err := os.OpenFile(path+"-shm", os.O_RDWR, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return func() {}, nil
		}
		return nil, err
	}
	for i := 0; i < 8; i++ {
		if err := lockSHMByte(f, i, true); err != nil {
			for j := i - 1; j >= 0; j-- {
				_ = unlockSHMByte(f, j)
			}
			_ = f.Close()
			return nil, err
		}
	}
	return func() {
		for i := 7; i >= 0; i-- {
			_ = unlockSHMByte(f, i)
		}
		_ = f.Close()
	}, nil
}

// lockSHMForCheckpointDB is lockSHMForCheckpoint plus the in-process reader gate. A reader on
// this path holds a read mark, and a checkpoint must not pull the frames out from under it.
func (db *DB) lockSHMForCheckpointDB() (func(), error) {
	if db.pathLock != nil {
		if err := db.pathLock.beginSHMCheckpoint(); err != nil {
			return nil, err
		}
		f, err := db.pathLock.acquireSHMFileForCheckpoint(db.path, false)
		if err != nil {
			db.pathLock.endSHMCheckpoint()
			if os.IsNotExist(err) {
				return func() {}, nil
			}
			return nil, err
		}
		for i := 0; i < 8; i++ {
			if err := lockSHMByte(f, i, true); err != nil {
				for j := i - 1; j >= 0; j-- {
					_ = unlockSHMByte(f, j)
				}
				db.pathLock.releaseSHMFileForCheckpoint()
				db.pathLock.endSHMCheckpoint()
				return nil, err
			}
		}
		return func() {
			for i := 7; i >= 0; i-- {
				_ = unlockSHMByte(f, i)
			}
			db.pathLock.releaseSHMFileForCheckpoint()
			db.pathLock.endSHMCheckpoint()
		}, nil
	}
	return lockSHMForCheckpoint(db.path)
}

// lockSHMForCheckpointTx takes the shm locks a checkpoint needs when the caller is the write
// transaction itself. The writer already holds the write lock (index 0) on its own descriptor, so
// only the checkpoint, recovery and read locks remain, and they are taken on that descriptor:
// taking them on a second descriptor in the same process would not exclude this process's own
// writer lock.
func lockSHMForCheckpointTx(t *Tx) (func(), error) {
	if t == nil {
		return func() {}, nil
	}
	if t.db != nil {
		if err := t.db.pathLock.beginSHMCheckpoint(); err != nil {
			return nil, err
		}
	}
	if t.shmFile == nil {
		release, err := lockSHMForCheckpoint(t.db.path)
		if err != nil {
			t.db.pathLock.endSHMCheckpoint()
			return nil, err
		}
		return func() {
			release()
			t.db.pathLock.endSHMCheckpoint()
		}, nil
	}
	f := t.shmFile
	for i := 1; i < 8; i++ {
		if err := lockSHMByte(f, i, true); err != nil {
			for j := i - 1; j >= 1; j-- {
				_ = unlockSHMByte(f, j)
			}
			t.db.pathLock.endSHMCheckpoint()
			return nil, err
		}
	}
	return func() {
		for i := 7; i >= 1; i-- {
			_ = unlockSHMByte(f, i)
		}
		t.db.pathLock.endSHMCheckpoint()
	}, nil
}

// claimSHMReadMark takes a read mark for exactly frame on f. inUse reports the slots this process
// already holds; a slot held for the same frame is shared rather than locked twice, and a slot held
// for another frame is left alone. The caller serialises claims on f.
func claimSHMReadMark(f *os.File, frame uint32, inUse func(slot int) bool) (*shmReadMark, error) {
	if frame == 0 {
		return nil, ErrLocked
	}
	for attempt := 0; attempt < 8; attempt++ {
		st, err := readSHMState(f)
		if err != nil {
			return nil, err
		}
		if st.hdr.MXFrame < frame {
			return nil, ErrLocked
		}
		// A mark already at this frame can be shared, whether this process holds it or another
		// one does.
		for i := 1; i < shmReadMarkCount; i++ {
			if st.marks[i] != frame {
				continue
			}
			if err := lockSHMByte(f, 3+i, false); err != nil {
				if err == ErrLocked {
					continue
				}
				return nil, err
			}
			after, err := readSHMState(f)
			if err == nil && after.marks[i] == frame {
				return &shmReadMark{f: f, slot: i, frame: frame, minFrame: after.backfill + 1}, nil
			}
			_ = unlockSHMByte(f, 3+i)
		}
		// No mark at this frame: take a free slot and set it.
		for i := 1; i < shmReadMarkCount; i++ {
			if inUse(i) {
				continue
			}
			if err := lockSHMByte(f, 3+i, true); err != nil {
				if err == ErrLocked {
					continue
				}
				return nil, err
			}
			cur, err := readSHMState(f)
			if err != nil {
				_ = unlockSHMByte(f, 3+i)
				return nil, err
			}
			if cur.hdr.MXFrame < frame {
				_ = unlockSHMByte(f, 3+i)
				return nil, ErrLocked
			}
			var b [4]byte
			binary.NativeEndian.PutUint32(b[:], frame)
			if _, err := f.WriteAt(b[:], int64(shmReadMarkBase+4*i)); err != nil {
				_ = unlockSHMByte(f, 3+i)
				return nil, err
			}
			if err := unlockSHMByte(f, 3+i); err != nil {
				return nil, err
			}
			if err := lockSHMByte(f, 3+i, false); err != nil {
				if err == ErrLocked {
					continue
				}
				return nil, err
			}
			after, err := readSHMState(f)
			if err == nil && after.marks[i] == frame {
				return &shmReadMark{f: f, slot: i, frame: frame, minFrame: after.backfill + 1}, nil
			}
			_ = unlockSHMByte(f, 3+i)
		}
	}
	return nil, ErrLocked
}
