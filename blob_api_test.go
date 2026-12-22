package sqlite

import (
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

// The incremental blob API on values that spill over one page, on a text column, and on the
// tables it must refuse, with the C library reading what the handles wrote.
func TestBlobAPILargeAndText(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blob2.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(id INTEGER PRIMARY KEY, b BLOB, s TEXT)")
	mustExecT(t, db, "CREATE TABLE wr(k TEXT PRIMARY KEY, b BLOB) WITHOUT ROWID")
	big := make([]byte, 10000)
	for i := range big {
		big[i] = byte(i % 251)
	}
	if _, err := db.ExecArgs("INSERT INTO t VALUES(1, ?, ?)", big, "hello text"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecArgs("INSERT INTO wr VALUES('a', ?)", []byte{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	b, err := db.OpenBlob("t", "b", 1, true)
	if err != nil {
		t.Fatal(err)
	}
	if b.Size() != len(big) {
		t.Fatalf("size = %d, want %d", b.Size(), len(big))
	}
	// Read across a page boundary and write inside the original length in a few places.
	got := make([]byte, 3000)
	if n, err := b.ReadAt(got, 900); err != nil || n != len(got) {
		t.Fatalf("cross-page read: %d %v", n, err)
	}
	for i := range got {
		if got[i] != big[900+i] {
			t.Fatalf("byte %d = %d, want %d", 900+i, got[i], big[900+i])
		}
	}
	if _, err := b.WriteAt([]byte{0xAA, 0xBB}, 1024); err != nil {
		t.Fatal(err)
	}
	if _, err := b.WriteAt([]byte{0xCC}, 9999); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	// The C library reads back exactly the bytes the handle wrote.
	c := runSQLite(t, path, "SELECT hex(substr(b, 1024, 4)), hex(substr(b, 9999, 2)), length(b) FROM t WHERE id = 1;")
	want := strings.ToUpper(strings.Join([]string{
		hexOf([]byte{big[1023], 0xAA, 0xBB, big[1026]}),
		hexOf([]byte{big[9998], 0xCC}),
		"10000",
	}, "|")) + "\n"
	if c != want {
		t.Fatalf("C read %q, want %q", c, want)
	}
	// A text value is a blob to the API, as in the C library.
	tb, err := db.OpenBlob("t", "s", 1, false)
	if err != nil {
		t.Fatalf("opening a text column: %v", err)
	}
	if tb.Size() != len("hello text") {
		t.Fatalf("text size = %d", tb.Size())
	}
	tb.Close()
	// A WITHOUT ROWID table has no rowid to open a blob on.
	if _, err := db.OpenBlob("wr", "b", 0, false); err == nil {
		t.Fatalf("opening a blob on a WITHOUT ROWID table succeeded")
	}
	// A missing row, a missing column and a missing table are errors, not panics.
	for _, c := range []struct {
		table, column string
		rowid         int64
	}{
		{"t", "b", 42},
		{"t", "nope", 1},
		{"nope", "b", 1},
		{"t", "id", 1},
	} {
		if _, err := db.OpenBlob(c.table, c.column, c.rowid, false); err == nil {
			t.Fatalf("opening %s.%s rowid %d succeeded", c.table, c.column, c.rowid)
		} else if errors.Is(err, io.EOF) {
			t.Fatalf("opening %s.%s rowid %d returned EOF", c.table, c.column, c.rowid)
		}
	}
	if got := trimRows(queryText(t, db, "PRAGMA integrity_check")); got != "ok" {
		t.Fatalf("integrity: %s", got)
	}
}

func hexOf(b []byte) string {
	const digits = "0123456789ABCDEF"
	out := make([]byte, 0, len(b)*2)
	for _, v := range b {
		out = append(out, digits[v>>4], digits[v&0xf])
	}
	return string(out)
}
