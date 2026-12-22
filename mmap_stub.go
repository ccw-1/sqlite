//go:build windows || zos || !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package sqlite

import "os"

func mapFile(f *os.File, size int64) ([]byte, error) { return nil, nil }

func unmapFile(b []byte) error { return nil }
