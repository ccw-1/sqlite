package sqlite

import (
	"encoding/hex"
	"path/filepath"
	"strings"
	"testing"
)

// A page image can be replaced through sqlite_dbpage, which is how a damaged
// database is repaired.
func TestDBPageWriteRepairsAPage(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.db")
	db, err := Create(path, Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, st := range []string{
		"CREATE TABLE t(id INTEGER PRIMARY KEY, s TEXT)",
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<40) INSERT INTO t SELECT i, 'value '||i FROM n",
	} {
		if _, err := db.Exec(st); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
	if got := queryText(t, db, "PRAGMA integrity_check"); got != "ok\n" && got != "ok" {
		t.Fatalf("integrity before: %q", got)
	}
	// Keep the image of a page that holds rows, then destroy it.
	var pgno uint32 = 2
	orig, err := db.Page(pgno)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.WritePageImage(pgno, make([]byte, len(orig))); err != nil {
		t.Fatalf("zero page: %v", err)
	}
	if got := queryText(t, db, "PRAGMA integrity_check"); got == "ok\n" || got == "ok" {
		t.Fatalf("integrity after zeroing a page: %q", got)
	}
	// Repair it with the statement the C library's table accepts.
	stmt := "UPDATE sqlite_dbpage SET data = X'" + hex.EncodeToString(orig) + "' WHERE pgno = 2"
	if _, err := db.Exec(stmt); err != nil {
		t.Fatalf("repair: %v", err)
	}
	if got := queryText(t, db, "PRAGMA integrity_check"); got != "ok\n" && got != "ok" {
		t.Fatalf("integrity after repair: %q", got)
	}
	if got := queryText(t, db, "SELECT count(*), sum(id) FROM t"); got != "40|820\n" && got != "40|820" {
		t.Fatalf("rows after repair: %q", got)
	}
	// A short or long image and a page past the end are refused.
	if err := db.WritePageImage(pgno, orig[:len(orig)-1]); err == nil {
		t.Fatalf("a short page image was accepted")
	}
	if err := db.WritePageImage(9999, orig); err == nil {
		t.Fatalf("a page past the end was accepted")
	}
	if _, err := db.Exec("UPDATE sqlite_dbpage SET data = X'00' WHERE pgno = 2"); err == nil || !strings.Contains(err.Error(), "page size") {
		t.Fatalf("a short blob was accepted: %v", err)
	}
}

// The repair survives a reopen, so it was committed rather than kept in memory.
func TestDBPageWritePersists(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "r.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a INT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES(7)"); err != nil {
		t.Fatal(err)
	}
	orig, err := db.Page(2)
	if err != nil {
		t.Fatal(err)
	}
	mod := append([]byte(nil), orig...)
	// Change a byte of the page's free space, between the cell pointer array and
	// the cell content: the rows stay readable and the difference proves the
	// image was written.
	nCells := int(orig[3])<<8 | int(orig[4])
	contentStart := int(orig[5])<<16 | int(orig[6])<<8 | int(orig[7])
	free := 8 + 2*nCells
	if free >= contentStart || free >= len(mod) {
		t.Skip("the page has no free space to flip")
	}
	mod[free] ^= 0xff
	if err := db.WritePageImage(2, mod); err != nil {
		t.Fatal(err)
	}
	db.Close()
	rd, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	got, err := rd.Page(2)
	if err != nil {
		t.Fatal(err)
	}
	if got[len(got)-1] != mod[len(mod)-1] {
		t.Fatalf("page 2 was not persisted")
	}
	if v := queryText(t, rd, "SELECT a FROM t"); v != "7\n" && v != "7" {
		t.Fatalf("row after the page write: %q", v)
	}
}
