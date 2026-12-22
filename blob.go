package sqlite

import (
	"fmt"
	"io"
	"strings"
)

// BlobHandle is an open incremental blob on one row of a rowid table.
// Writes are limited to the current value length, as in SQLite's blob API.
type BlobHandle struct {
	db       *DB
	table    string
	column   string
	rowid    int64
	data     []byte
	writable bool
	closed   bool
}

// OpenBlob opens the BLOB value in table.column at rowid. The value must
// already exist. Writes are allowed only when writable is true.
func (db *DB) OpenBlob(table, column string, rowid int64, writable bool) (*BlobHandle, error) {
	if writable && !db.writable {
		return nil, ErrReadOnly
	}
	lease1, err := db.readLock()
	if err != nil {
		return nil, err
	}
	defer db.readUnlock(lease1)
	tables, err := db.tables()
	if err != nil {
		return nil, err
	}
	var tab *Table
	for _, t := range tables {
		if foldName(t.Name) == foldName(table) {
			tab = t
			break
		}
	}
	if tab == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoTable, table)
	}
	if tab.WithoutRowid || tab.RootPage == 0 {
		return nil, fmt.Errorf("%w: blob without rowid", ErrUnsupported)
	}
	ci := -1
	for i := range tab.Columns {
		if foldName(tab.Columns[i].Name) == foldName(column) {
			ci = i
			break
		}
	}
	if ci < 0 {
		return nil, fmt.Errorf("%w: %s.%s", ErrNoTable, table, column)
	}
	vals, exists, err := db.getRow(tab, rowid)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%w: no such row", ErrNoRow)
	}
	if ci >= len(vals) {
		return nil, fmt.Errorf("%w: blob column", ErrNoTable)
	}
	var data []byte
	switch vals[ci].Kind {
	case KindBlob:
		data = append([]byte(nil), vals[ci].Bytes...)
	case KindText:
		data = append([]byte(nil), vals[ci].Bytes...)
	case KindNull:
		data = nil
	default:
		return nil, fmt.Errorf("%w: column is not a blob or text", ErrConstraint)
	}
	return &BlobHandle{db: db, table: tab.Name, column: tab.Columns[ci].Name, rowid: rowid, data: data, writable: writable}, nil
}

func (b *BlobHandle) Size() int { return len(b.data) }

func (b *BlobHandle) ReadAt(p []byte, off int64) (int, error) {
	if b.closed {
		return 0, ErrDone
	}
	if off < 0 {
		return 0, fmt.Errorf("%w: negative blob offset", ErrSyntax)
	}
	if off >= int64(len(b.data)) {
		return 0, io.EOF
	}
	n := copy(p, b.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (b *BlobHandle) WriteAt(p []byte, off int64) (int, error) {
	if b.closed {
		return 0, ErrDone
	}
	if !b.writable {
		return 0, ErrReadOnly
	}
	if off < 0 {
		return 0, fmt.Errorf("%w: negative blob offset", ErrSyntax)
	}
	if off+int64(len(p)) > int64(len(b.data)) {
		return 0, fmt.Errorf("%w: blob write past end", ErrConstraint)
	}
	if len(p) == 0 {
		return 0, nil
	}
	copy(b.data[off:], p)
	sql := "UPDATE " + quoteIdent(b.table) + " SET " + quoteIdent(b.column) + "=? WHERE rowid=?"
	if _, err := b.db.ExecArgs(sql, Blob(b.data), Int(b.rowid)); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (b *BlobHandle) Close() error {
	b.closed = true
	return nil
}

// BlobColumnName reports the column spelling used by the handle.
func (b *BlobHandle) BlobColumnName() string { return strings.TrimSpace(b.column) }
