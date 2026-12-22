//go:build !windows

package sqlite

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// The C library locks one byte per shm lock index at this offset in the -shm file:
// (22+SQLITE_SHM_NLOCK)*4 = 120. The eight bytes are the write, checkpoint, recovery and five
// reader locks; the byte at 120+i is lock index i.
const shmLockBase = 120

// lockSHMByte takes an advisory lock on one shm lock byte and reports ErrLocked when another
// process holds it in a conflicting mode.
func lockSHMByte(f *os.File, index int, write bool) error {
	if f == nil || index < 0 || index > 8 {
		return fmt.Errorf("shm lock index %d out of range", index)
	}
	lk := syscall.Flock_t{Whence: 0, Start: shmLockBase + int64(index), Len: 1}
	if write {
		lk.Type = syscall.F_WRLCK
	} else {
		lk.Type = syscall.F_RDLCK
	}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
		if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EAGAIN) {
			return ErrLocked
		}
		return fmt.Errorf("lock shm byte %d: %w", index, err)
	}
	return nil
}

func unlockSHMByte(f *os.File, index int) error {
	if f == nil || index < 0 || index > 8 {
		return fmt.Errorf("shm lock index %d out of range", index)
	}
	lk := syscall.Flock_t{Type: syscall.F_UNLCK, Whence: 0, Start: shmLockBase + int64(index), Len: 1}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk); err != nil {
		return fmt.Errorf("unlock shm byte %d: %w", index, err)
	}
	return nil
}
