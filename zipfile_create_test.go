package sqlite

import (
	"os"
	"path/filepath"
	"testing"
)

// SQLite creates the archive on the first write, so a table over a path that
// does not exist yet is accepted and starts empty.
func TestZipFileCreateMissing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "z.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	missing := filepath.Join(dir, "missing.zip")
	if _, err := db.Exec("CREATE VIRTUAL TABLE z USING zipfile('" + missing + "')"); err != nil {
		t.Fatalf("CREATE VIRTUAL TABLE over a missing archive: %v", err)
	}
	if got := queryText(t, db, "SELECT count(*) FROM z"); got != "0" {
		t.Fatalf("rows in a missing archive: %q", got)
	}
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("the archive was created before a write")
	}
	if _, err := db.Exec("INSERT INTO z(name,data) VALUES('a.txt','x')"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(missing); err != nil {
		t.Fatalf("the archive was not created by the write: %v", err)
	}
}
