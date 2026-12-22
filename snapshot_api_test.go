package sqlite

import (
	"errors"
	"path/filepath"
	"testing"
)

// DB.Snapshot gives a caller its own consistent view. A writer on the original
// handle may commit while the snapshot is read, and the snapshot does not see the
// commit; closing it lets a checkpoint run again.
func TestSnapshotAPI(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "api.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "PRAGMA journal_mode=wal")
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, db, "BEGIN")
	for i := 0; i < 100; i++ {
		mustExecT(t, db, "INSERT INTO t(b) VALUES('one')")
	}
	mustExecT(t, db, "COMMIT")

	snap, err := db.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	// A read on the snapshot.
	if got := queryText(t, snap, "SELECT count(*) FROM t"); got != "100" {
		t.Fatalf("snapshot count = %q", got)
	}
	// A write on the original handle does not change the snapshot.
	mustExecT(t, db, "INSERT INTO t(b) VALUES('two')")
	if got := queryText(t, db, "SELECT count(*) FROM t"); got != "101" {
		t.Fatalf("count after the write = %q", got)
	}
	if got := queryText(t, snap, "SELECT count(*) FROM t"); got != "100" {
		t.Fatalf("snapshot count after the write = %q, want 100", got)
	}
	// A checkpoint waits for the snapshot.
	if got := queryText(t, db, "PRAGMA wal_checkpoint(TRUNCATE)"); got[:2] != "1|" {
		t.Fatalf("checkpoint beside a snapshot = %q, want busy", got)
	}
	// A snapshot cannot be written, and a database with no file has none.
	if _, err := snap.Exec("INSERT INTO t(b) VALUES('x')"); err == nil {
		t.Fatal("a snapshot accepted a write")
	}
	mem, err := Create(filepath.Join(dir, "mem.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	_ = mem.Close()
	if _, err := (&DB{}).Snapshot(); err == nil {
		t.Fatal("a handle with no path returned a snapshot")
	}
	if err := snap.Close(); err != nil {
		t.Fatal(err)
	}
	// The wait is gone, so the checkpoint runs.
	if got := queryText(t, db, "PRAGMA wal_checkpoint(TRUNCATE)"); got[:2] != "0|" {
		t.Fatalf("checkpoint after the snapshot closed = %q", got)
	}
	if got := queryText(t, db, "SELECT count(*) FROM t"); got != "101" {
		t.Fatalf("count = %q", got)
	}
}

// A snapshot needs a write-ahead log: without one a commit rewrites the main file
// under the reader.
func TestSnapshotWithoutWAL(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "plain.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY)")
	mustExecT(t, db, "INSERT INTO t VALUES(1),(2),(3)")
	if _, err := db.Snapshot(); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Snapshot without a log: %v, want ErrUnsupported", err)
	}
	if got := queryText(t, db, "SELECT count(*) FROM t"); got != "3" {
		t.Fatalf("count = %q", got)
	}
}
