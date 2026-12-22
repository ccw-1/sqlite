//go:build windows

package sqlite

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

const shmLockBase = 120

// lockSHMByte takes an advisory lock on one shm lock byte, the Windows equivalent of the Unix
// byte-range lock.
func lockSHMByte(f *os.File, index int, write bool) error {
	if f == nil || index < 0 || index > 8 {
		return fmt.Errorf("shm lock index %d out of range", index)
	}
	flags := uintptr(lockfileFailImmediately)
	if write {
		flags |= lockfileExclusiveLock
	}
	ov := syscall.Overlapped{Offset: uint32(shmLockBase + index)}
	r, _, err := procLockFileEx.Call(uintptr(f.Fd()), flags, 0, 1, 0, uintptr(unsafe.Pointer(&ov)))
	if r != 0 {
		return nil
	}
	if err == errorLockViolation || err == syscall.ERROR_IO_PENDING || err == syscall.Errno(0) {
		return ErrLocked
	}
	return err
}

func unlockSHMByte(f *os.File, index int) error {
	if f == nil || index < 0 || index > 8 {
		return fmt.Errorf("shm lock index %d out of range", index)
	}
	ov := syscall.Overlapped{Offset: uint32(shmLockBase + index)}
	r, _, err := procUnlockFileEx.Call(uintptr(f.Fd()), 0, 1, 0, uintptr(unsafe.Pointer(&ov)))
	if r != 0 {
		return nil
	}
	if err == syscall.Errno(0) {
		return nil
	}
	return err
}
