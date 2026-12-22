package sqlite

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestCReaderSeesPublishedCommits keeps a C connection open across its own read transactions while
// this engine commits. The connection does not re-read the log on its own, so the new rows appear
// only because the commit advances the wal-index it has mapped. Before the commit-time update the
// counts stayed at three.
func TestCReaderSeesPublishedCommits(t *testing.T) {
	holder := buildWALHolder(t)
	if holder == "" {
		t.Skip("no C compiler or SQLite source tree to build the holder")
	}
	path := filepath.Join(t.TempDir(), "publish.db")
	db, err := Create(path, Options{WAL: true, SharedWAL: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	noSync(t, db)
	mustExecT(t, db, "PRAGMA busy_timeout=5000")
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'a'),(2,'b'),(3,'c')")

	cmd := exec.Command(holder, path, "4", "poll")
	out := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(out.String(), "count 3") {
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(out.String(), "count 3") {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("the C reader did not start: %q", out.String())
	}
	mustExecT(t, db, "INSERT INTO t VALUES(4,'d')")
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the C reader: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "count 4") {
		t.Fatalf("the C reader did not see the commit: %q", out.String())
	}
}

// TestSHMRegionExistsWithSharedWAL checks that the option creates the region on the first commit
// and advances it on the next.
func TestSHMRegionExistsWithSharedWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	db, err := Create(path, Options{WAL: true, SharedWAL: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	noSync(t, db)
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'a')")
	raw, err := os.ReadFile(path + "-shm")
	if err != nil {
		t.Fatalf("-shm was not published: %v", err)
	}
	h1, _, err := parseWALIndex(raw)
	if err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "INSERT INTO t VALUES(2,'b')")
	raw, err = os.ReadFile(path + "-shm")
	if err != nil {
		t.Fatal(err)
	}
	h2, pages, err := parseWALIndex(raw)
	if err != nil {
		t.Fatal(err)
	}
	if h2.MXFrame <= h1.MXFrame {
		t.Fatalf("mxFrame did not advance: %d -> %d", h1.MXFrame, h2.MXFrame)
	}
	if len(pages) != int(h2.MXFrame) {
		t.Fatalf("%d frame entries for mxFrame %d", len(pages), h2.MXFrame)
	}
}

// TestSHMRegionCreatedByDefault checks that a writable WAL handle publishes its wal-index without
// an option: the first commit creates the region and the second advances it.
func TestSHMRegionCreatedByDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "default.db")
	db, err := Create(path, Options{WAL: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	noSync(t, db)
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY)")
	mustExecT(t, db, "INSERT INTO t VALUES(1)")
	raw, err := os.ReadFile(path + "-shm")
	if err != nil {
		t.Fatalf("-shm was not published: %v", err)
	}
	h1, _, err := parseWALIndex(raw)
	if err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "INSERT INTO t VALUES(2)")
	raw, err = os.ReadFile(path + "-shm")
	if err != nil {
		t.Fatal(err)
	}
	h2, _, err := parseWALIndex(raw)
	if err != nil {
		t.Fatal(err)
	}
	if h2.MXFrame <= h1.MXFrame {
		t.Fatalf("mxFrame did not advance: %d -> %d", h1.MXFrame, h2.MXFrame)
	}
}

// TestSharedWALAlternatesWithCReder keeps a C connection reading while this engine commits one row
// at a time and runs a checkpoint in the middle. The C reader must see every committed count, and
// the checkpoint may run or wait depending on where the reader is, but it must not lose a row.
func TestSharedWALAlternatesWithCReder(t *testing.T) {
	holder := buildWALHolder(t)
	if holder == "" {
		t.Skip("no C compiler or SQLite source tree to build the holder")
	}
	path := filepath.Join(t.TempDir(), "alt.db")
	db, err := Create(path, Options{WAL: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	noSync(t, db)
	mustExecT(t, db, "PRAGMA busy_timeout=5000")
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'a'),(2,'b'),(3,'c')")
	cmd := exec.Command(holder, path, "8", "poll")
	out := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor := func(want string) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(out.String(), want) {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("the C reader never printed %q: %q", want, out.String())
	}
	waitFor("count 3")
	for i := 4; i <= 8; i++ {
		mustExecT(t, db, "INSERT INTO t VALUES("+strconv.Itoa(i)+",'x')")
		if i == 6 {
			// The checkpoint may run while the reader is between statements, or wait for its
			// read mark; either is correct.
			if err := db.Checkpoint(); err != nil && err != ErrLocked && err != ErrBusy {
				t.Fatalf("checkpoint: %v", err)
			}
		}
		waitFor("count " + strconv.Itoa(i))
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the C reader: %v\n%s", err, out.String())
	}
	if got := trimRows(queryText(t, db, "SELECT count(*), sum(a) FROM t")); got != "8|36" {
		t.Fatalf("final rows %q, want 8|36", got)
	}
	if got := trimRows(queryText(t, db, "PRAGMA integrity_check")); got != "ok" {
		t.Fatalf("integrity_check = %q", got)
	}
}
