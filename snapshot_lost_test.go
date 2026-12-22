package sqlite

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A reader snapshot cannot hold off a checkpoint run by another process: the wait a
// snapshot puts in front of a checkpoint is an in-process counter. When the log
// under a snapshot is truncated, the pinned byte offsets would serve zeroed pages,
// so the stream reports ErrSnapshotLost instead of mixing two states. The rows it
// returned before the error are the snapshot's own.
func TestSnapshotLostWhenLogTruncated(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lost.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "PRAGMA journal_mode=wal")
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b INT)")
	mustExecT(t, db, "BEGIN")
	// Enough rows that the snapshot's warm cache cannot hold them all, so the rest
	// has to come from the log.
	for i := 0; i < 60000; i++ {
		mustExecT(t, db, "INSERT INTO t(b) VALUES(1)")
	}
	mustExecT(t, db, "COMMIT")
	rows, err := db.QueryStream("SELECT a, b FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path+"-wal", 0); err != nil {
		t.Fatal(err)
	}
	n := 0
	for rows.Next() {
		if rows.Values()[1].Int != 1 {
			t.Fatalf("row %d holds %v, which is not from the snapshot", n, rows.Values())
		}
		n++
	}
	err = rows.Err()
	rows.Close()
	if err == nil {
		t.Fatalf("the stream returned all %d rows and no error after the log was truncated", n)
	}
	if !errors.Is(err, ErrSnapshotLost) {
		t.Fatalf("unexpected error after %d rows: %v", n, err)
	}
	if n >= 60000 {
		t.Fatalf("the stream read %d rows, so the error came too late", n)
	}
}

// With the in-process gate disabled, a checkpoint runs under a live snapshot, as one
// from another process would. The stream must then either finish with its own rows
// or report the loss; it must never mix the two states.
func TestSnapshotBesideForeignCheckpoint(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "foreign.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExecT(t, db, "PRAGMA journal_mode=wal")
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b INT)")
	mustExecT(t, db, "BEGIN")
	for i := 0; i < 20; i++ {
		mustExecT(t, db, "INSERT INTO t(b) VALUES(1)")
	}
	mustExecT(t, db, "COMMIT")
	rows, err := db.QueryStream("SELECT a, b FROM t")
	if err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "BEGIN")
	for i := 0; i < 800; i++ {
		mustExecT(t, db, "INSERT INTO t(b) VALUES(2)")
	}
	mustExecT(t, db, "COMMIT")
	db.checkpointGate = false
	db.mu.Lock()
	_, cerr := db.checkpointPagesNoLock(-1)
	db.mu.Unlock()
	db.checkpointGate = true
	if cerr != nil {
		t.Fatalf("checkpoint under the snapshot: %v", cerr)
	}
	n := 0
	for rows.Next() {
		if got := rows.Values()[1].Int; got != 1 {
			t.Fatalf("row %d holds %d, which is not from the snapshot", n, got)
		}
		n++
	}
	err = rows.Err()
	rows.Close()
	if err == nil && n != 20 {
		t.Fatalf("the stream returned %d rows and no error; its snapshot holds 20", n)
	}
	if err != nil && !errors.Is(err, ErrSnapshotLost) {
		t.Fatalf("unexpected error after %d rows: %v", n, err)
	}
}
