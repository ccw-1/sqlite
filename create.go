package sqlite

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
)

// Options control Create.
type Options struct {
	// PageSize is 512, 1024, 2048, 4096, 8192, 16384, 32768 or 65536 bytes.
	// Zero means 4096.
	PageSize int
	// Overwrite removes an existing database and its journals first.
	Overwrite bool
	// WAL creates a write-ahead-log database. The first write creates the
	// -wal file and commits there; the main file is updated by a checkpoint.
	WAL bool
	// Reserved is the number of bytes reserved at the end of every page.
	// Zero means no reserved space. The usable page area must stay at least
	// 480 bytes.
	Reserved int
	// SharedWAL is kept for compatibility. A writable WAL handle now always
	// publishes the write-ahead log's wal-index (-shm), so a C library
	// connection holding the region open sees this engine's commits.
	SharedWAL bool
}

// Create writes a new empty SQLite 3.54.1 database. The result opens with
// SQLite and with Open; the schema table is page 1 and is empty.
func Create(path string, opts Options) (*DB, error) {
	ps := opts.PageSize
	if ps == 0 {
		ps = defaultPageSize
	}
	if ps < minPageSize || ps > maxPageSize || ps&(ps-1) != 0 {
		return nil, fmt.Errorf("%w: page size %d", ErrSyntax, ps)
	}
	if opts.Reserved < 0 || opts.Reserved > ps-480 {
		return nil, fmt.Errorf("%w: reserved bytes %d", ErrSyntax, opts.Reserved)
	}
	if !opts.Overwrite {
		if _, err := os.Stat(path); err == nil {
			return nil, ErrExists
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	if opts.Overwrite {
		for _, suffix := range []string{"", "-journal", "-wal", "-shm", "-wal.idx"} {
			if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	// z/OS tags a new file as text while opening it. Set the binary tag after
	// the file exists and reopen it, so the handle cannot keep a text tag.
	if err := f.Close(); err != nil {
		os.Remove(path)
		return nil, err
	}
	if err := prepareDBFile(path); err != nil {
		os.Remove(path)
		return nil, err
	}
	f, err = os.OpenFile(path, os.O_RDWR, 0o644)
	if err != nil {
		os.Remove(path)
		return nil, err
	}
	page := make([]byte, ps)
	writeVersion := byte(1)
	if opts.WAL {
		writeVersion = 2
	}
	h := Header{
		PageSize:          ps,
		Reserved:          opts.Reserved,
		WriteVersion:      writeVersion,
		ReadVersion:       writeVersion,
		MaxPayloadFrac:    64,
		MinPayloadFrac:    32,
		LeafPayloadFrac:   32,
		FileChangeCounter: 1,
		PageCount:         1,
		SchemaCookie:      1,
		SchemaFormat:      4,
		Encoding:          EncUTF8,
		VersionValidFor:   1,
		SQLiteVersion:     sqliteVersionNumber,
	}
	encodeHeader(page, h)
	// Page 1 starts with the 100-byte database header; its b-tree header
	// follows at offset 100.
	page[headerSize] = byte(pageLeafTable)
	binary.BigEndian.PutUint16(page[headerSize+5:], uint16(ps-opts.Reserved))
	if _, err := f.Write(page); err != nil {
		f.Close()
		os.Remove(path)
		return nil, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(path)
		return nil, err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return nil, err
	}
	db, err := Open(path)
	if err != nil {
		return nil, err
	}
	db.sharedWAL = true
	return db, nil
}
