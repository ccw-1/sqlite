//go:build windows

package sqlite

import (
	"os"
	"syscall"
	"unsafe"
)

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = kernel32.NewProc("LockFileEx")
	procUnlockFileEx = kernel32.NewProc("UnlockFileEx")
)

const (
	lockfileFailImmediately = 0x00000001
	lockfileExclusiveLock   = 0x00000002
	errorLockViolation      = syscall.Errno(33)
)

// lockFile takes a whole-file Windows range lock. LockFileEx is advisory but
// every SQLite process in the same session honours the same byte range, so an
// external writer cannot overlap this transaction. The lock is taken from
// offset zero over the maximum range and never blocks.
func lockFile(f *os.File, write bool) error {
	if f == nil {
		return ErrReadOnly
	}
	flags := uintptr(lockfileFailImmediately)
	if write {
		flags |= lockfileExclusiveLock
	}
	var ov syscall.Overlapped
	r, _, err := procLockFileEx.Call(
		uintptr(f.Fd()), flags, 0,
		0xffffffff, 0xffffffff,
		uintptr(unsafe.Pointer(&ov)),
	)
	if r != 0 {
		return nil
	}
	if err == errorLockViolation || err == syscall.ERROR_IO_PENDING {
		return ErrLocked
	}
	if err == syscall.Errno(0) {
		return ErrLocked
	}
	return err
}

func unlockFile(f *os.File) error {
	if f == nil {
		return nil
	}
	var ov syscall.Overlapped
	r, _, err := procUnlockFileEx.Call(
		uintptr(f.Fd()), 0,
		0xffffffff, 0xffffffff,
		uintptr(unsafe.Pointer(&ov)),
	)
	if r != 0 {
		return nil
	}
	if err == syscall.Errno(0) {
		return nil
	}
	return err
}

// The C library's WAL-mode shared byte range.
const (
	walSharedFirst = 0x40000002
	walSharedSize  = 510
)

func lockFileSharedWAL(f *os.File) error {
	if f == nil {
		return ErrReadOnly
	}
	ov := syscall.Overlapped{Offset: uint32(walSharedFirst)}
	r, _, err := procLockFileEx.Call(uintptr(f.Fd()), lockfileFailImmediately, 0,
		walSharedSize, 0, uintptr(unsafe.Pointer(&ov)))
	if r != 0 {
		return nil
	}
	if err == errorLockViolation || err == syscall.ERROR_IO_PENDING || err == syscall.Errno(0) {
		return ErrLocked
	}
	return err
}

func unlockFileSharedWAL(f *os.File) error {
	if f == nil {
		return nil
	}
	ov := syscall.Overlapped{Offset: uint32(walSharedFirst)}
	r, _, err := procUnlockFileEx.Call(uintptr(f.Fd()), 0, walSharedSize, 0, uintptr(unsafe.Pointer(&ov)))
	if r != 0 {
		return nil
	}
	if err == syscall.Errno(0) {
		return nil
	}
	return err
}
