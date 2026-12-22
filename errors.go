package sqlite

import (
	"errors"
	"fmt"
)

var (
	// ErrNotSQLite reports a file without a SQLite header.
	ErrNotSQLite = errors.New("not a SQLite 3 database")
	// ErrUnsupported reports a legal SQLite feature that this engine omits.
	ErrUnsupported = errors.New("unsupported by this engine")
	// ErrCorrupt reports a structural inconsistency in the file.
	ErrCorrupt = errors.New("corrupt database")
	// ErrNoModule reports an unknown virtual table module.
	ErrNoModule = errors.New("no such module")

	// ErrReadOnly reports a write against a read-only handle. The text is the
	// one the C library uses so a script sees the same message.
	ErrReadOnly = errors.New("attempt to write a readonly database")
	// ErrBusy reports a second write transaction on one handle.
	ErrBusy = errors.New("database is busy")
	// ErrSnapshotLost reports a reader snapshot whose file was rewritten by a
	// checkpoint in another process. The rows read before it are correct; the
	// stream stops instead of mixing two states.
	ErrSnapshotLost = errors.New("reader snapshot was invalidated by a checkpoint in another process")
	// ErrLocked reports a database file locked by another process.
	ErrLocked = errors.New("database is locked")
	// ErrDone reports an operation on a finished transaction.
	ErrDone = errors.New("transaction is finished")
	// ErrFull reports that the database reached max_page_count.
	ErrFull = errors.New("database or disk is full")
	// ErrConstraint reports a duplicate rowid, a duplicate table name, or
	// another constraint this package enforces.
	ErrConstraint = errors.New("constraint failed")
	// ErrNoTable reports a missing table.
	ErrNoTable = errors.New("no such table")
	// ErrNoRow reports a missing row.
	ErrNoRow = errors.New("no such row")
	// ErrNoColumn reports a missing column.
	ErrNoColumn = errors.New("no such column")
	// ErrSyntax reports a statement this package cannot parse.
	ErrSyntax = errors.New("syntax error")
	// ErrExists reports Create against an existing file.
	ErrExists = errors.New("database already exists")
)

func errf(format string, args ...any) error {
	return fmt.Errorf(format, args...)
}

func corruptf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrCorrupt, fmt.Sprintf(format, args...))
}
