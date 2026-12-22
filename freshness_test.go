package sqlite

import (
	"path/filepath"
	"testing"
)

// A statement skips the freshness check (two stats and a header read) when its
// handle is the only writable one on the path. These are the cases that must keep
// that check: a second writable handle, and a read-only handle.
func TestFreshnessAcrossHandles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fresh.db")
	db1, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db1.Close()
	mustExecT(t, db1, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	// The first read leaves db1 with a valid stamp.
	if got := queryText(t, db1, "SELECT count(*) FROM t"); got != "0" {
		t.Fatalf("empty count = %q", got)
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatalf("second writable handle: %v", err)
	}
	defer db2.Close()
	mustExecT(t, db2, "INSERT INTO t(b) VALUES('from db2')")
	if got := queryText(t, db1, "SELECT count(*) FROM t"); got != "1" {
		t.Fatalf("db1 did not see db2's commit: count = %q", got)
	}
	// A read-only handle always refreshes.
	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if got := queryText(t, ro, "SELECT count(*) FROM t"); got != "1" {
		t.Fatalf("read-only handle counts %q", got)
	}
	mustExecT(t, db1, "INSERT INTO t(b) VALUES('from db1')")
	if got := queryText(t, ro, "SELECT count(*) FROM t"); got != "2" {
		t.Fatalf("read-only handle did not see the later commit: count = %q", got)
	}
	// Once the second writer is closed, db1 is alone again and its own writes are
	// visible to it without a check.
	if err := db2.Close(); err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db1, "INSERT INTO t(b) VALUES('alone')")
	if got := queryText(t, db1, "SELECT count(*) FROM t"); got != "3" {
		t.Fatalf("sole writer counts %q", got)
	}
}
