package sqlite

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestLargeSparseFileOpen(t *testing.T) {
	if testing.Short() || strconv.IntSize < 64 {
		t.Skip("large sparse file")
	}
	path := filepath.Join(t.TempDir(), "large.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT); INSERT INTO t VALUES (1,'one')"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	const size = int64(3 << 30)
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		t.Skipf("sparse file: %v", err)
	}
	f.Close()
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := pragmaCount(t, db, "PRAGMA page_count"); got != 2 {
		t.Fatalf("page_count = %d, want the header page count 2", got)
	}
	rows, err := db.Query("SELECT count(*) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() || rows.Values()[0].Int != 1 {
		t.Fatalf("large file read: %v", rows.Values())
	}
	rows.Close()
}

func TestMaxPageCount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "maxpages.db")
	db, err := Create(path, Options{PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	pages := pragmaCount(t, db, "PRAGMA page_count")
	if pages < 1 {
		t.Fatalf("page_count %d", pages)
	}
	if _, err := db.Exec("PRAGMA max_page_count = " + strconv.FormatInt(pages, 10)); err != nil {
		t.Fatal(err)
	}
	if got := pragmaCount(t, db, "PRAGMA page_count"); got > pragmaCount(t, db, "PRAGMA max_page_count") {
		t.Fatalf("page_count %d above max %d", got, pragmaCount(t, db, "PRAGMA max_page_count"))
	}
	body := strings.Repeat("x", 5000)
	if _, err := db.Exec("INSERT INTO t VALUES (1,'" + body + "')"); !errors.Is(err, ErrFull) {
		t.Fatalf("oversized insert: %v", err)
	}
	rows, err := db.Query("SELECT count(*) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() || rows.Values()[0].Int != 0 {
		t.Fatalf("row survived failed commit: %v", rows.Values())
	}
	rows.Close()
	if _, err := db.Exec("PRAGMA max_page_count = 1073741823"); err != nil {
		t.Fatal(err)
	}
}
