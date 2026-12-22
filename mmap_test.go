package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestMmapSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mmap.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INT); INSERT INTO t VALUES (1),(2),(3)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA mmap_size=65536"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT a FROM t ORDER BY a")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1\n2\n3" {
		t.Fatalf("mmap read: %q", got)
	}
	if _, err := db.Exec("PRAGMA mmap_size=0"); err != nil {
		t.Fatal(err)
	}
	if db.mmapData != nil {
		t.Fatal("mmap not released")
	}
	rows, err = db.Query("SELECT count(*) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "3" {
		t.Fatalf("after unmap: %q", got)
	}
}
