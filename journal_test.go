package sqlite

import (
	"os"
	"path/filepath"
	"testing"
)

func TestJournalRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateTable("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Insert("t", Int(1), Text("before")); err != nil {
		t.Fatal(err)
	}
	pages := db.FilePages()
	ps := db.PageSize()
	page1, err := db.Page(1)
	if err != nil {
		t.Fatal(err)
	}
	page2, err := db.Page(2)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if err := writeJournal(path, ps, int64(pages), []journalRecord{{1, page1}, {2, page2}}, true); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(make([]byte, ps), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(make([]byte, ps), int64(ps)); err != nil {
		t.Fatal(err)
	}
	f.Close()
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tab, err := db.Table("t")
	if err != nil {
		t.Fatal(err)
	}
	var got string
	if err := db.ScanTable(tab, func(_ int64, vals []Value) error {
		got = vals[1].Text(db.Encoding())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got != "before" {
		t.Fatalf("recovered value %q", got)
	}
	if _, err := os.Stat(path + "-journal"); !os.IsNotExist(err) {
		t.Fatalf("journal not removed: %v", err)
	}
}
