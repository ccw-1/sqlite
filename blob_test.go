package sqlite

import (
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

func TestIncrementalBlob(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blob.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(id INTEGER PRIMARY KEY, b BLOB); INSERT INTO t VALUES (1, x'01020304')"); err != nil {
		t.Fatal(err)
	}
	b, err := db.OpenBlob("t", "b", 1, true)
	if err != nil {
		t.Fatal(err)
	}
	if b.Size() != 4 {
		t.Fatalf("size: %d", b.Size())
	}
	buf := make([]byte, 2)
	if n, err := b.ReadAt(buf, 1); err != nil || n != 2 || string(buf) != "\x02\x03" {
		t.Fatalf("read: %d %v %x", n, err, buf)
	}
	if _, err := b.WriteAt([]byte{9}, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := b.WriteAt([]byte{7, 8}, 3); !errors.Is(err, ErrConstraint) {
		t.Fatalf("past-end write: %v", err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT hex(b) FROM t WHERE id=1")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "01020904" {
		t.Fatalf("blob after write: %q", got)
	}
	b, err = db.OpenBlob("t", "b", 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.WriteAt([]byte{1}, 0); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("read-only write: %v", err)
	}
	if _, err := b.ReadAt(make([]byte, 1), 99); !errors.Is(err, io.EOF) {
		t.Fatalf("past-end read: %v", err)
	}
	b.Close()
}
