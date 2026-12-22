package sqlite

import (
	"fmt"
	"os"
	"time"
)

// The deadman-switch byte follows the eight lock bytes. The C library uses it to decide whether
// this is the first connection to a -shm file: the first one takes it exclusively, truncates the
// file and downgrades to shared. Every connection holds it shared for as long as the file is open,
// so a later connection does not truncate a live region.
const shmDMSIndex = 8

// openSHMFile opens path's wal-index and joins the deadman-switch protocol, so a C connection never
// mistakes this process for the first one and truncates a live region. When create is set and the
// file is new, the caller writes the region; the file is left at the three-byte marker the C
// library uses until then.
func openSHMFile(path string, create bool) (*os.File, error) {
	flags := os.O_RDWR
	if create {
		flags |= os.O_CREATE
	}
	for attempt := 0; attempt < 200; attempt++ {
		f, err := os.OpenFile(path, flags, 0o644)
		if err != nil {
			return nil, err
		}
		if err := lockSHMByte(f, shmDMSIndex, true); err == nil {
			// First connection: start from the marker the C library leaves, then downgrade.
			if err := f.Truncate(3); err != nil {
				f.Close()
				return nil, err
			}
			if err := lockSHMByte(f, shmDMSIndex, false); err != nil {
				f.Close()
				return nil, err
			}
			return f, nil
		} else if err != ErrLocked {
			f.Close()
			return nil, err
		}
		// Another connection is initialising the region. Wait for it, then join as a reader.
		_ = f.Close()
		time.Sleep(time.Millisecond)
		f, err = os.OpenFile(path, flags, 0o644)
		if err != nil {
			return nil, err
		}
		if err := lockSHMByte(f, shmDMSIndex, false); err == nil {
			return f, nil
		} else if err != ErrLocked {
			f.Close()
			return nil, err
		}
		f.Close()
	}
	return nil, fmt.Errorf("wal-index: the deadman switch stayed locked")
}
