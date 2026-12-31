//go:build !windows

package sqlite

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// lockFile takes a whole-file advisory write lock. The range starts at byte 0
// and has length 0, which means to end of file. This overlaps SQLite's
// PENDING, RESERVED and SHARED lock bytes, so an external SQLite writer or
// reader cannot hold the file while this transaction runs.
func lockFile(f *os.File, write bool) error {
	if f == nil {
		return ErrReadOnly
	}
	lk := syscall.Flock_t{Whence: 0, Start: 0, Len: 0}
	if write {
		lk.Type = syscall.F_WRLCK
	} else {
		lk.Type = syscall.F_RDLCK
	}
	was := noteFileLock(f, 0, 0, true)
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
		if !was {
			forgetFileLock(f, 0, 0)
		}
		if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EAGAIN) {
			return ErrLocked
		}
		return fmt.Errorf("lock database: %w", err)
	}
	if traceWriter {
		fmt.Fprintf(os.Stderr, "LOCK pid=%d write=%v\n", os.Getpid(), write)
	}
	return nil
}

func unlockFile(f *os.File) error {
	if f == nil {
		return nil
	}
	if traceWriter {
		fmt.Fprintf(os.Stderr, "UNLOCK pid=%d\n", os.Getpid())
	}
	lk := syscall.Flock_t{Type: syscall.F_UNLCK, Whence: 0, Start: 0, Len: 0}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
		return fmt.Errorf("unlock database: %w", err)
	}
	noteFileLock(f, 0, 0, false)
	return nil
}

// The C library's WAL-mode locks on the database file are a shared byte range, not the whole
// file. A WAL writer holds that range shared while it appends, which keeps a checkpointer or a
// closing connection from removing the log without blocking other WAL readers and writers.
const (
	walSharedFirst = 0x40000002
	walSharedSize  = 510
)

func lockFileSharedWAL(f *os.File) error {
	return lockFileRange(f, walSharedFirst, walSharedSize, false)
}

func unlockFileSharedWAL(f *os.File) error {
	return unlockFileRange(f, walSharedFirst, walSharedSize)
}

func lockFileRange(f *os.File, start, length int64, write bool) error {
	if f == nil {
		return ErrReadOnly
	}
	lk := syscall.Flock_t{Whence: 0, Start: start, Len: length}
	if write {
		lk.Type = syscall.F_WRLCK
	} else {
		lk.Type = syscall.F_RDLCK
	}
	was := noteFileLock(f, start, length, true)
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
		if !was {
			forgetFileLock(f, start, length)
		}
		if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EAGAIN) {
			return ErrLocked
		}
		return fmt.Errorf("lock database range: %w", err)
	}
	return nil
}

func unlockFileRange(f *os.File, start, length int64) error {
	if f == nil {
		return nil
	}
	lk := syscall.Flock_t{Type: syscall.F_UNLCK, Whence: 0, Start: start, Len: length}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
		return fmt.Errorf("unlock database range: %w", err)
	}
	noteFileLock(f, start, length, false)
	return nil
}
