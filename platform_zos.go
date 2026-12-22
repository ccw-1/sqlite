//go:build zos

package sqlite

import (
	"errors"
	"fmt"
	"syscall"
)

// A z/OS file with CCSID 0xFFFF and no text flag is treated as binary. Go
// creates a new file as text (CCSID 819) unless the tag is changed.
var binaryFileTag = []byte{0xFF, 0xFF, 0x00, 0x00}

func prepareDBFile(path string) error {
	err := syscall.Setxattr(path, "system.filetag", binaryFileTag, 0)
	if err == nil || errors.Is(err, syscall.ENOSYS) {
		return nil
	}
	return fmt.Errorf("set database file tag: %w", err)
}

func checkDBFileTag(path string) error {
	size, err := syscall.Getxattr(path, "system.filetag", nil)
	if errors.Is(err, syscall.ENOATTR) || errors.Is(err, syscall.ENODATA) || errors.Is(err, syscall.ENOSYS) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read database file tag: %w", err)
	}
	if size < 2 {
		return nil
	}
	buf := make([]byte, size)
	if _, err := syscall.Getxattr(path, "system.filetag", buf); err != nil {
		return fmt.Errorf("read database file tag: %w", err)
	}
	if len(buf) >= 2 && buf[0] == 0xFF && buf[1] == 0xFF {
		return nil
	}
	return fmt.Errorf("%s: database file is text-tagged; retag it as binary (chtag -b)", path)
}
