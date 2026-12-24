package sqlite

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func appendRawWALFrame(t *testing.T, path string, w *walLog, pgno, nTruncate uint32, page []byte, badChecksum bool) {
	t.Helper()
	frame := make([]byte, walFrameHdr+len(page))
	binary.BigEndian.PutUint32(frame[0:4], pgno)
	binary.BigEndian.PutUint32(frame[4:8], nTruncate)
	copy(frame[8:16], w.salt[:])
	s1, s2 := walChecksum(w.big, frame[0:8], w.s1, w.s2)
	s1, s2 = walChecksum(w.big, page, s1, s2)
	if badChecksum {
		s1 ^= 0xffffffff
	}
	binary.BigEndian.PutUint32(frame[16:20], s1)
	binary.BigEndian.PutUint32(frame[20:24], s2)
	copy(frame[walFrameHdr:], page)
	f, err := os.OpenFile(path+"-wal", os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(frame); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func resetWALReadCaches(path string) {
	clearWALIndexCache()
	os.Remove(walIdxPath(path))
	removeSHM(path)
}

// A valid frame after the last commit belongs to a transaction that never
// committed. The next writer must truncate it away instead of rolling it into
// the next commit, and the checksum chain must resume at the last commit.
func TestWALTrailingUncommittedFrameDiscarded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trail.db")
	db, err := Create(path, Options{WAL: true, PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE a(x INTEGER); CREATE TABLE b(x INTEGER);"); err != nil {
		t.Fatal(err)
	}
	tabB, err := db.Table("b")
	if err != nil {
		t.Fatal(err)
	}
	oldBPage, err := db.Page(tabB.RootPage)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO b VALUES(42)"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	resetWALReadCaches(path)
	w := readWALFrames(t, path)
	appendRawWALFrame(t, path, w, tabB.RootPage, 0, oldBPage, false)
	w.close()
	resetWALReadCaches(path)

	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := queryText(t, db, "SELECT x FROM b"); got != "42" {
		t.Fatalf("uncommitted frame changed the committed row: %q", got)
	}
	// Writing another table must not commit the stale page for b.
	if _, err := db.Exec("INSERT INTO a VALUES(1)"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	resetWALReadCaches(path)

	check, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	if got := queryText(t, check, "SELECT x FROM b"); got != "42" {
		t.Fatalf("after the next commit b holds %q, want 42", got)
	}
	if got := queryText(t, check, "SELECT x FROM a"); got != "1" {
		t.Fatalf("a holds %q, want 1", got)
	}
	if got := trimRows(queryText(t, check, "PRAGMA integrity_check")); got != "ok" {
		t.Fatalf("integrity_check: %s", got)
	}
}

// A torn frame after the last commit must not advance the checksum recorded for
// the sidecar. Otherwise the next append chains from the torn frame and a full
// replay rejects the new commit.
func TestWALBadTailFrameDoesNotPoisonNextCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.db")
	db, err := Create(path, Options{WAL: true, PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(x INTEGER); INSERT INTO t VALUES(1);"); err != nil {
		t.Fatal(err)
	}
	page1, err := db.Page(1)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	resetWALReadCaches(path)
	w := readWALFrames(t, path)
	appendRawWALFrame(t, path, w, 1, 0, page1, true)
	w.close()
	resetWALReadCaches(path)

	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES(2)"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	resetWALReadCaches(path)

	check, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	if got := queryText(t, check, "SELECT count(*) FROM t"); got != "2" {
		t.Fatalf("count after a bad tail frame = %q, want 2", got)
	}
	if got := trimRows(queryText(t, check, "PRAGMA integrity_check")); got != "ok" {
		t.Fatalf("integrity_check: %s", got)
	}
}
