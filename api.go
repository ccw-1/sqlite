package sqlite

import (
	"fmt"
	"sort"
)

// Writable reports whether this handle can start a write transaction.
func (db *DB) Writable() bool { return db.writable && db.f != nil }

// Encoding returns the database text encoding.
func (db *DB) Encoding() TextEncoding { return db.hdr.Encoding }

// SQLiteVersion returns the library version number stored in the header when
// this package last wrote the database.
func (db *DB) SQLiteVersion() uint32 { return db.hdr.SQLiteVersion }

// Table returns a table by name, using SQLite's ASCII-only case folding.
func (db *DB) Table(name string) (*Table, error) {
	lease1, err := db.readLock()
	if err != nil {
		return nil, err
	}
	defer db.readUnlock(lease1)
	return db.tableLookup(name)
}

func (db *DB) tableLookup(name string) (*Table, error) {
	tables, err := db.tables()
	if err != nil {
		return nil, err
	}
	want := foldName(name)
	for _, t := range tables {
		if foldName(t.Name) == want {
			return t, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrNoTable, name)
}

// TableNames returns the user table names in schema order.
func (db *DB) TableNames() ([]string, error) {
	lease2, err := db.readLock()
	if err != nil {
		return nil, err
	}
	defer db.readUnlock(lease2)
	tables, err := db.tables()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(tables))
	for _, t := range tables {
		out = append(out, t.Name)
	}
	sort.Strings(out)
	return out, nil
}
