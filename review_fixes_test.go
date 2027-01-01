package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

// openFilesUnder counts this process's open descriptors that point below dir.
func openFilesUnder(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skip("no /proc/self/fd")
	}
	var out []string
	for _, e := range ents {
		if l, err := os.Readlink("/proc/self/fd/" + e.Name()); err == nil && strings.HasPrefix(l, dir) {
			out = append(out, l)
		}
	}
	return out
}

// TestCellSizeCheckInteriorPage checks that cell_size_check reads an interior
// page's cell pointers after its 12-byte header, not its right-most child pointer.
func TestCellSizeCheckInteriorPage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "csc.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT); INSERT INTO t SELECT value, printf('%050d', value) FROM generate_series(1,3000)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA cell_size_check=ON"); err != nil {
		t.Fatal(err)
	}
	db.cache.clear()
	rows, err := db.Query("SELECT count(*) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "3000" {
		t.Fatalf("count = %q", got)
	}
}

// TestWALCloseReleasesSHMDescriptor checks that closing a database that read
// through wal-index read marks leaves no descriptor open.
func TestWALCloseReleasesSHMDescriptor(t *testing.T) {
	dir := t.TempDir()
	db, err := Create(filepath.Join(dir, "w.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA journal_mode=WAL; CREATE TABLE t(a); INSERT INTO t VALUES(1)"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		rows, err := db.Query("SELECT * FROM t")
		if err != nil {
			t.Fatal(err)
		}
		collect(t, rows)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if left := openFilesUnder(t, dir); len(left) != 0 {
		t.Fatalf("descriptors left open after Close: %v", left)
	}
}

// testJournal builds a rollback journal of segments. Each segment has its own header at a
// sector boundary, as the C library writes one after every journal sync.
func testJournal(pageSize int, dbPages uint32, seed uint32, segments [][]journalRecord, torn bool) []byte {
	const sector = 512
	var out []byte
	for _, recs := range segments {
		hdr := make([]byte, sector)
		binary.BigEndian.PutUint64(hdr[0:8], journalMagic)
		binary.BigEndian.PutUint32(hdr[8:12], uint32(len(recs)))
		binary.BigEndian.PutUint32(hdr[12:16], seed)
		binary.BigEndian.PutUint32(hdr[16:20], dbPages)
		binary.BigEndian.PutUint32(hdr[20:24], sector)
		binary.BigEndian.PutUint32(hdr[24:28], uint32(pageSize))
		out = append(out, hdr...)
		for _, r := range recs {
			rec := make([]byte, 8+pageSize)
			binary.BigEndian.PutUint32(rec[0:4], r.pgno)
			copy(rec[4:], r.page)
			binary.BigEndian.PutUint32(rec[4+pageSize:], journalChecksum(seed, r.page))
			out = append(out, rec...)
		}
		for len(out)%sector != 0 {
			out = append(out, 0)
		}
	}
	if torn {
		// Spoil the last record's checksum.
		out[len(out)-1-(len(out)%sector)] ^= 0xff
	}
	return out
}

// journalFixture creates a database with several pages and returns its path and raw bytes.
func journalFixture(t *testing.T) (string, []byte, int) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "jf.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT); INSERT INTO t SELECT value, printf('%060d', value) FROM generate_series(1,200)"); err != nil {
		t.Fatal(err)
	}
	ps := db.PageSize()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw)/ps < 6 {
		t.Fatalf("fixture has only %d pages", len(raw)/ps)
	}
	return path, raw, ps
}

func scribblePages(t *testing.T, path string, ps int, pgnos ...uint32) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, p := range pgnos {
		if _, err := f.WriteAt(bytes.Repeat([]byte{0xAA}, ps), int64(p-1)*int64(ps)); err != nil {
			t.Fatal(err)
		}
	}
}

func pageOf(raw []byte, ps int, pgno uint32) []byte {
	return raw[(int(pgno)-1)*ps : int(pgno)*ps]
}

// TestJournalRollbackOfWrittenPagesByC overwrites database pages, leaves the journal this
// engine writes beside them, and checks that the C library restores the originals. The
// journal needs SQLite's per-record checksum for that.
func TestJournalRollbackOfWrittenPagesByC(t *testing.T) {
	path, raw, ps := journalFixture(t)
	recs := []journalRecord{{2, pageOf(raw, ps, 2)}, {3, pageOf(raw, ps, 3)}}
	if err := writeJournal(path, ps, int64(len(raw)/ps), recs, false); err != nil {
		t.Fatal(err)
	}
	scribblePages(t, path, ps, 2, 3)
	out := strings.TrimSpace(runSQLite(t, path, "SELECT count(*) FROM t; PRAGMA integrity_check;"))
	if out != "200\nok" {
		t.Fatalf("C did not roll back the journal: %q", out)
	}
}

// TestJournalReplayStopsAtTornRecord checks that a record whose checksum fails ends the
// replay, keeping the records before it, instead of making the database unopenable.
func TestJournalReplayStopsAtTornRecord(t *testing.T) {
	path, raw, ps := journalFixture(t)
	recs := []journalRecord{{2, pageOf(raw, ps, 2)}, {3, pageOf(raw, ps, 3)}}
	j := testJournal(ps, uint32(len(raw)/ps), 0x1234567, [][]journalRecord{recs}, true)
	if err := os.WriteFile(path+"-journal", j, 0o644); err != nil {
		t.Fatal(err)
	}
	scribblePages(t, path, ps, 2)
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open with a torn journal: %v", err)
	}
	db.Close()
	got, _ := os.ReadFile(path)
	if !bytes.Equal(pageOf(got, ps, 2), pageOf(raw, ps, 2)) {
		t.Fatal("the record before the torn one was not restored")
	}
	if _, err := os.Stat(path + "-journal"); !os.IsNotExist(err) {
		t.Fatalf("journal still present: %v", err)
	}
}

// TestJournalReplaysEverySegment checks that records after the first journal header, which
// the C library writes after a mid-transaction sync, are restored too.
func TestJournalReplaysEverySegment(t *testing.T) {
	path, raw, ps := journalFixture(t)
	segs := [][]journalRecord{
		{{2, pageOf(raw, ps, 2)}},
		{{3, pageOf(raw, ps, 3)}, {4, pageOf(raw, ps, 4)}},
	}
	j := testJournal(ps, uint32(len(raw)/ps), 0x7654321, segs, false)
	if err := os.WriteFile(path+"-journal", j, 0o644); err != nil {
		t.Fatal(err)
	}
	scribblePages(t, path, ps, 2, 3, 4)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	got, _ := os.ReadFile(path)
	for _, p := range []uint32{2, 3, 4} {
		if !bytes.Equal(pageOf(got, ps, p), pageOf(raw, ps, p)) {
			t.Fatalf("page %d was not restored", p)
		}
	}
}

// TestNoJournalLeftAfterWALCheckpointTrim checks that the rollback-style commit which trims
// the main file after a checkpoint does not leave its journal behind. A journal that outlives
// the commit is hot: the next open would restore the old page 1 over the trimmed file.
func TestNoJournalLeftAfterWALCheckpointTrim(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trim.db")
	db, err := Create(path, Options{WAL: true, PageSize: 512})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT); INSERT INTO t SELECT value, printf('%050d', value) FROM generate_series(1,2000)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM t"); err != nil {
		t.Fatal(err)
	}
	if err := db.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + "-journal"); !os.IsNotExist(err) {
		t.Fatalf("a journal outlived the commit: %v", err)
	}
	want := db.hdr.PageCount
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if again.hdr.PageCount != want {
		t.Fatalf("page count after reopen = %d, want %d", again.hdr.PageCount, want)
	}
}

// TestLeavingWALLeavesNoJournal checks that the commit which rewrites page 1 when the mode
// leaves WAL finishes its journal under the new mode.
func TestLeavingWALLeavesNoJournal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leave.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a); INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"wal", "delete"} {
		rows, err := db.Query("PRAGMA journal_mode=" + m)
		if err != nil {
			t.Fatal(err)
		}
		collect(t, rows)
	}
	if _, err := os.Stat(path + "-journal"); !os.IsNotExist(err) {
		t.Fatalf("a journal outlived the mode switch: %v", err)
	}
}

// TestCloseOfSecondHandleKeepsWriterLock checks that closing another handle on the same
// file does not drop the lock a write transaction holds. POSIX record locks belong to the
// process, so closing any descriptor on the file would otherwise release them.
func TestCloseOfSecondHandleKeepsWriterLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keep.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT); INSERT INTO t VALUES(1,'one')"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("INSERT INTO t VALUES(2,'two')"); err != nil {
		t.Fatal(err)
	}
	other, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(sqliteCLI(t), "-batch", path)
	cmd.Stdin = strings.NewReader("INSERT INTO t VALUES(3,'three');\n")
	out, cerr := cmd.CombinedOutput()
	if !strings.Contains(string(out), "locked") {
		t.Fatalf("the writer's lock was lost when a second handle closed: %q (%v)", out, cerr)
	}
	// The deferred descriptor goes away with the lock.
	tx.Rollback()
	pathLocksMu.Lock()
	p := pathLocks[mustAbs(t, path)]
	n := len(p.pending)
	pathLocksMu.Unlock()
	if n != 0 {
		t.Fatalf("%d descriptors still pending after the lock was released", n)
	}
}

func mustAbs(t *testing.T, p string) string {
	t.Helper()
	a, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// TestDriverKeepsWALOfZeroByteFile checks that opening a zero-byte main file whose rows live
// in its write-ahead log through database/sql does not delete the log.
func TestDriverKeepsWALOfZeroByteFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "z.db")
	db, err := Create(path, Options{WAL: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a); INSERT INTO t VALUES (1),(2),(3)"); err != nil {
		t.Fatal(err)
	}
	// Copy the database as the log holds it, with a main file that is still empty.
	raw, err := os.ReadFile(path + "-wal")
	if err != nil || len(raw) == 0 {
		t.Skipf("no log to keep: %v", err)
	}
	db.Close()
	dst := filepath.Join(dir, "copy.db")
	if err := os.WriteFile(dst, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := prepareDBFile(dst); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst+"-wal", raw, 0o644); err != nil {
		t.Fatal(err)
	}
	conn, err := sql.Open("sqlite", dst)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var n int
	if err := conn.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("rows = %d, want 3", n)
	}
}

// TestDriverQueryBehindTransactionHonorsContext checks that a statement on a second pooled
// connection, which waits behind an open transaction, gives up when its context is done
// instead of blocking for good.
func TestDriverQueryBehindTransactionHonorsContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ctx.db")
	pool, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec("CREATE TABLE t(a)"); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		var n int
		done <- pool.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n)
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context deadline exceeded", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the query ignored its context")
	}
	// The same wait for a write and for BeginTx.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel2()
	if _, err := pool.ExecContext(ctx2, "INSERT INTO t VALUES (2)"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ExecContext err = %v", err)
	}
	ctx3, cancel3 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel3()
	if _, err := pool.BeginTx(ctx3, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("BeginTx err = %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := pool.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil || n != 1 {
		t.Fatalf("after commit: %d, %v", n, err)
	}
}

// TestHeapLimitEndsWithTheHandle checks that PRAGMA soft_heap_limit, which sets the
// runtime's process-wide memory limit, does not outlive the handle that set it.
func TestHeapLimitEndsWithTheHandle(t *testing.T) {
	before := debug.SetMemoryLimit(-1)
	a, err := Create(filepath.Join(t.TempDir(), "a.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := Create(filepath.Join(t.TempDir(), "b.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Exec("PRAGMA soft_heap_limit=2000000000000"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Exec("PRAGMA soft_heap_limit=1000000000000"); err != nil {
		t.Fatal(err)
	}
	if got := debug.SetMemoryLimit(-1); got != 1000000000000 {
		t.Fatalf("limit with two handles = %d, want the lowest", got)
	}
	b.Close()
	if got := debug.SetMemoryLimit(-1); got != 2000000000000 {
		t.Fatalf("limit after closing the lowest = %d", got)
	}
	a.Close()
	if got := debug.SetMemoryLimit(-1); got != before {
		t.Fatalf("limit after closing every handle = %d, want %d", got, before)
	}
}
