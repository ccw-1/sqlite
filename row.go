package sqlite

import (
	"encoding/binary"
	"io"
)

// getRow reads one row by rowid from a committed table. The caller must hold a
// read lock. The returned values are the record values in declaration order.
func (db *DB) getRow(tab *Table, rowid int64) ([]Value, bool, error) {
	vals, ok, err := db.getStoredRow(tab, rowid)
	if err != nil || !ok {
		return nil, ok, err
	}
	return rowValuesForTable(tab, rowid, vals)
}

// rowValuesForTable expands a stored record into declared column order and
// computes generated columns.
func rowValuesForTable(tab *Table, rowid int64, stored []Value) ([]Value, bool, error) {
	vals, err := tableValuesFromStored(tab, rowid, stored)
	if err != nil {
		return nil, false, err
	}
	if tab.RowidAlias >= 0 && tab.RowidAlias < len(vals) {
		vals[tab.RowidAlias] = Int(rowid)
	}
	return vals, true, nil
}

// getStoredRow reads the raw record of a row.
func (db *DB) getStoredRow(tab *Table, rowid int64) ([]Value, bool, error) {
	if tab.RootPage == 0 || tab.WithoutRowid {
		return nil, false, nil
	}
	pgno := tab.RootPage
	for depth := 0; depth < maxBtreeDepth; depth++ {
		page, err := db.pageView(pgno)
		if err != nil {
			return nil, false, err
		}
		ph, err := parsePageHeader(page, pgno)
		if err != nil {
			return nil, false, err
		}
		switch ph.typ {
		case pageInteriorTable:
			lo, hi := 0, ph.nCells
			for lo < hi {
				mid := (lo + hi) / 2
				off, err := cellOffset(page, ph, mid)
				if err != nil {
					return nil, false, err
				}
				if off+4 > len(page) {
					return nil, false, corruptf("page %d: truncated interior cell", pgno)
				}
				k, _, ok := decodeVarint(page[off+4:])
				if !ok {
					return nil, false, corruptf("page %d: bad interior key", pgno)
				}
				if int64(k) < rowid {
					lo = mid + 1
				} else {
					hi = mid
				}
			}
			if lo < ph.nCells {
				off, err := cellOffset(page, ph, lo)
				if err != nil {
					return nil, false, err
				}
				if off+4 > len(page) {
					return nil, false, corruptf("page %d: truncated interior cell", pgno)
				}
				pgno = binary.BigEndian.Uint32(page[off:])
			} else {
				pgno = ph.rightChild
			}
		case pageLeafTable:
			lo, hi := 0, ph.nCells
			for lo < hi {
				mid := (lo + hi) / 2
				off, err := cellOffset(page, ph, mid)
				if err != nil {
					return nil, false, err
				}
				_, n1, ok := decodeVarint(page[off:])
				if !ok {
					return nil, false, corruptf("page %d: bad payload length", pgno)
				}
				k, _, ok := decodeVarint(page[off+n1:])
				if !ok {
					return nil, false, corruptf("page %d: bad rowid", pgno)
				}
				if int64(k) < rowid {
					lo = mid + 1
				} else {
					hi = mid
				}
			}
			if lo >= ph.nCells {
				return nil, false, nil
			}
			off, err := cellOffset(page, ph, lo)
			if err != nil {
				return nil, false, err
			}
			cur := &TableCursor{db: db}
			rid, payload, err := cur.decodeLeafCell(page, off)
			if err != nil {
				return nil, false, err
			}
			if rid != rowid {
				return nil, false, nil
			}
			vals, err := DecodeRecord(payload)
			if err != nil {
				return nil, false, err
			}
			return vals, true, nil
		default:
			return nil, false, errf("%w: page %d is not a table page", ErrCorrupt, pgno)
		}
	}
	return nil, false, io.ErrUnexpectedEOF
}

// getWithoutRowidRow reads one row from a WITHOUT ROWID table by primary key.
// The caller must hold a read lock.
func (db *DB) getWithoutRowidRow(tab *Table, key []Value) ([]Value, bool, error) {
	if tab.RootPage == 0 || !tab.WithoutRowid || len(key) != len(tab.PKOrder) {
		return nil, false, nil
	}
	cur, err := db.NewIndexCursor(tab.RootPage)
	if err != nil {
		return nil, false, err
	}
	if err := cur.SeekPrefix(key); err != nil {
		return nil, false, err
	}
	payload, err := cur.Next()
	if err == io.EOF {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	stored, err := DecodeRecord(payload)
	if err != nil {
		return nil, false, err
	}
	vals := withoutRowidDeclValues(tab, stored)
	if !equalValues(withoutRowidKey(tab, vals), key) {
		return nil, false, nil
	}
	return vals, true, nil
}

// payloadFileOffset reports the byte offset in the database file where the
// record payload of the row with the given rowid starts. SQLite's
// sqlite_offset() returns this value: the offset of the row's record, not of
// the individual column (the C opcode that implements it ignores the column
// number).
func (db *DB) payloadFileOffset(tab *Table, rowid int64) (int64, bool, error) {
	if tab == nil || tab.WithoutRowid || tab.RootPage == 0 {
		return 0, false, nil
	}
	cur, err := db.NewTableCursor(tab.RootPage)
	if err != nil {
		return 0, false, err
	}
	if err := cur.SeekRowid(rowid); err != nil {
		if err == io.EOF {
			return 0, false, nil
		}
		return 0, false, err
	}
	got, _, err := cur.Next()
	if err == io.EOF {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if got != rowid {
		return 0, false, nil
	}
	page, err := db.pageView(cur.lastPgno)
	if err != nil {
		return 0, false, err
	}
	off := cur.lastCellOff
	_, n1, ok := decodeVarint(page[off:])
	if !ok {
		return 0, false, corruptf("cell at %d has no payload length", off)
	}
	_, n2, ok := decodeVarint(page[off+n1:])
	if !ok {
		return 0, false, corruptf("cell at %d has no rowid", off)
	}
	body := int64(off + n1 + n2)
	return (int64(cur.lastPgno)-1)*int64(db.pageSize) + body, true, nil
}
