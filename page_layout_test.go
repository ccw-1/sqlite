package sqlite

import (
	"encoding/binary"
	"errors"
	"path/filepath"
	"testing"
)

// Review finding F9: an append after a deferred store computed the new cell offset
// from storedUsed, which the flush inside mutate had already raised, so the page held
// a duplicate cell and overcounted. Every stored page must have used == the cell bytes
// and distinct cell offsets.
func TestAppendAfterDeferredStoreLayout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pl.db")
	db, err := Create(path, Options{PageSize: 4096})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c TEXT)")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	// Two rows so the leaf exists and holds cells.
	if _, err := tx.Exec("INSERT INTO t VALUES(1,'one','x')"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO t VALUES(2,'two','x')"); err != nil {
		t.Fatal(err)
	}
	// A deferred store (the insert above defers the leaf), a length change, then a
	// larger rowid on the same page: the sequence the review describes.
	if _, err := tx.Exec("INSERT INTO t VALUES(3,'three','x')"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("UPDATE t SET b = 'two-but-much-longer' WHERE a = 2"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO t VALUES(4,'four','x')"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Find the table leaf and check its layout.
	usable := db.usable
	bad := 0
	for pgno := uint32(1); pgno <= uint32(db.filePages); pgno++ {
		page, err := db.pageView(pgno)
		if err != nil {
			t.Fatalf("page %d: %v", pgno, err)
		}
		typ := page[0]
		if typ != 0x0d { // leaf table page
			continue
		}
		ho := 0
		if pgno == 1 {
			ho = 100
		}
		cells := int(binary.BigEndian.Uint16(page[ho+3 : ho+5]))
		cellStart := int(binary.BigEndian.Uint16(page[ho+5 : ho+7]))
		content := 0
		seen := make(map[int]bool, cells)
		for i := 0; i < cells; i++ {
			off := int(binary.BigEndian.Uint16(page[ho+8+2*i:]))
			if off < cellStart || off >= usable {
				t.Errorf("page %d cell %d offset %d outside %d..%d", pgno, i, off, cellStart, usable)
			}
			if seen[off] {
				t.Errorf("page %d has two cells at offset %d", pgno, off)
			}
			seen[off] = true
			content += tableCellSize(db, page, off)
		}
		if want := usable - cellStart; content != want {
			t.Errorf("page %d cells occupy %d bytes but %d are used", pgno, content, want)
			bad++
		}
	}
	if bad != 0 {
		t.Fatalf("%d pages have a wrong used count", bad)
	}
	if got := trimRows(queryText(t, db, "SELECT group_concat(b) FROM t ORDER BY a")); got != "one,two-but-much-longer,three,four" {
		t.Errorf("rows = %q", got)
	}
	if got := trimRows(queryText(t, db, "PRAGMA integrity_check")); got != "ok" {
		t.Errorf("integrity: %s", got)
	}
	if got := runSQLite(t, path, "PRAGMA integrity_check;"); got != "ok\n" {
		t.Errorf("C integrity: %q", got)
	}
}

// tableCellSize is the encoded size of a table leaf cell at off: the payload length,
// the rowid and the local part of the payload.
func tableCellSize(db *DB, page []byte, off int) int {
	plen, n, ok := decodeVarint(page[off:])
	if !ok || n <= 0 {
		return 0
	}
	pos := off + n
	_, m, ok := decodeVarint(page[pos:])
	if !ok || m <= 0 {
		return 0
	}
	pos += m
	return pos - off + db.localPayloadSize(int(plen), true)
}

// Review finding F10: a freelist trunk that cannot be read used to be swallowed, so
// the file grew and the corrupt freelist stayed. The transaction now fails.
func TestCorruptFreelistTrunkFailsCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fl.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		if _, err := tx.Exec("INSERT INTO t(b) VALUES('x')"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec("DELETE FROM t WHERE a > 2"); err != nil {
		t.Fatal(err)
	}
	// Page 1 is readable but is not a trunk, so its first words decode as an absurd
	// entry count. The allocation must record the failure and the commit report it.
	tx.w.hdr.FreelistTrunk = 1
	_, err = tx.Exec("INSERT INTO t(b) VALUES('trigger allocation')")
	if err == nil {
		err = tx.Commit()
	}
	if err == nil || !errors.Is(err, ErrCorrupt) {
		t.Fatalf("commit with a corrupt freelist returned %v, want a corrupt error", err)
	}
	_ = tx.Rollback()
	// The database is still usable.
	mustExecT(t, db, "INSERT INTO t(b) VALUES('after')")
	if got := trimRows(queryText(t, db, "PRAGMA integrity_check")); got != "ok" {
		t.Errorf("integrity: %s", got)
	}
}
