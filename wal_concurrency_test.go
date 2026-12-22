package sqlite

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// buildWALHolder compiles testdata/walholder.c against the amalgamation, or returns "" when
// there is no compiler or no source tree to build it from.
func buildWALHolder(t *testing.T) string {
	t.Helper()
	src := os.Getenv("SQLITE_SRC")
	if src == "" {
		home, err := homeDir()
		if err != nil {
			return ""
		}
		src = filepath.Join(home, "sqlite-src-3540100")
	}
	if _, err := os.Stat(filepath.Join(src, "sqlite3.c")); err != nil {
		return ""
	}
	cc, err := exec.LookPath("cc")
	if err != nil {
		return ""
	}
	// Compiling the amalgamation takes about ten seconds, so the binary is cached in the
	// temporary directory and rebuilt only when the source is newer.
	amalgamation := filepath.Join(src, "sqlite3.c")
	srcInfo, err := os.Stat("testdata/walholder.c")
	if err != nil {
		return ""
	}
	name := "walholder-" + strconv.FormatInt(srcInfo.ModTime().UnixNano(), 36) + "-" +
		strconv.FormatInt(fileSize(amalgamation), 36)
	out := filepath.Join(os.TempDir(), name)
	if info, err := os.Stat(out); err == nil && info.Size() > 0 {
		return out
	}
	tmp := out + ".tmp" + strconv.Itoa(os.Getpid())
	cmd := exec.Command(cc, "-O1", "-I"+src, "-o", tmp, "testdata/walholder.c",
		amalgamation, "-lpthread", "-ldl", "-lm")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Logf("not building the C holder: %v\n%s", err, b)
		return ""
	}
	if err := os.Rename(tmp, out); err != nil {
		return ""
	}
	return out
}

// TestCWriterIsInvisibleToOurReader has a C process hold a write transaction with an uncommitted
// row while this engine reads. The reader must never see that row: either the C writer's lock
// keeps it out, or it reads the last committed state.
func TestCWriterIsInvisibleToOurReader(t *testing.T) {
	holder := buildWALHolder(t)
	if holder == "" {
		t.Skip("no C compiler or SQLite source tree to build the writer")
	}
	path := filepath.Join(t.TempDir(), "w.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "PRAGMA journal_mode=wal")
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 20; i++ {
		if _, err := tx.ExecArgs("INSERT INTO t VALUES(?,?)", int64(i), "before"); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	db.Close()

	cmd := exec.Command(holder, path, "1", "write")
	out := &lockedBuffer{}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(out.String(), "holding") {
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(out.String(), "holding") {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("the C writer did not start: %q", out.String())
	}
	// Read while the writer's transaction is open. A refusal is correct; seeing the
	// uncommitted row is not.
	rd, err := Open(path)
	if err != nil {
		t.Fatalf("our open: %v", err)
	}
	mustExecT(t, rd, "PRAGMA busy_timeout=5000")
	rows, qerr := rd.Query("SELECT count(*), coalesce(group_concat(DISTINCT b),'') FROM t")
	if qerr == nil {
		got := trimRows(rowsText(collect(t, rows)))
		if strings.Contains(got, "c-uncommitted") {
			rd.Close()
			cmd.Process.Kill()
			cmd.Wait()
			t.Fatalf("the reader saw the C writer's uncommitted row: %q", got)
		}
	}
	rd.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the C writer failed: %v\n%s", err, out.String())
	}
	if got := strings.TrimSpace(out.String()); !strings.HasSuffix(got, "committed") {
		t.Fatalf("the C writer did not commit: %q", got)
	}
	// After the commit both engines see the row.
	ver, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ver.Close()
	if got := trimRows(queryText(t, ver, "SELECT count(*) FROM t")); got != "21" {
		t.Fatalf("row count after the C commit = %q, want 21", got)
	}
	if got := runSQLite(t, path, "SELECT count(*) FROM t;\nPRAGMA integrity_check;\n"); got != "21\nok\n" {
		t.Fatalf("C answered %q", got)
	}
}

// TestCWriterBlocksOurWriter has a C process hold a write transaction while this engine writes.
// Without a busy timeout the write must be refused, and with one it must wait and then land, so
// neither engine loses the other's row.
func TestCWriterBlocksOurWriter(t *testing.T) {
	holder := buildWALHolder(t)
	if holder == "" {
		t.Skip("no C compiler or SQLite source tree to build the writer")
	}
	path := filepath.Join(t.TempDir(), "w2.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "PRAGMA journal_mode=wal")
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'before')")
	db.Close()

	cmd := exec.Command(holder, path, "1", "write")
	out := &lockedBuffer{}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(out.String(), "holding") {
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(out.String(), "holding") {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("the C writer did not start: %q", out.String())
	}
	w, err := Open(path)
	if err != nil {
		t.Fatalf("our open: %v", err)
	}
	if _, err := w.Exec("INSERT INTO t VALUES(100,'ours')"); err == nil {
		w.Close()
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("our write went through while the C writer held its transaction")
	}
	mustExecT(t, w, "PRAGMA busy_timeout=10000")
	if _, err := w.Exec("INSERT INTO t VALUES(101,'ours-after-wait')"); err != nil {
		w.Close()
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("our write did not go through after waiting: %v", err)
	}
	w.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the C writer failed: %v\n%s", err, out.String())
	}
	// Both rows are there: the C library's and this engine's.
	ver, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ver.Close()
	// Row 100 is absent because its insert was the one refused above; 101 and 2000 are the
	// engine's and the C library's committed rows.
	if got := trimRows(queryText(t, ver, "SELECT group_concat(a) FROM (SELECT a FROM t ORDER BY a)")); got != "1,101,2000" {
		t.Fatalf("rows = %q, want 1,101,2000", got)
	}
	if got := runSQLite(t, path, "SELECT count(*) FROM t;\nPRAGMA integrity_check;\n"); got != "3\nok\n" {
		t.Fatalf("C answered %q", got)
	}
}

// lockedBuffer collects the child's output from the two goroutines os/exec writes stdout and
// stderr with.
type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// fileSize returns the size of a file, or 0 when it cannot be read.
func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// TestCReaderBlocksOurWALWriter has a C process hold a write-ahead-log read transaction while
// this engine tries to write. The C reader must see one stable snapshot, this engine's write
// must be refused rather than corrupt the log, and a retry with a busy timeout must go through
// once the reader commits.
func TestCReaderDoesNotBlockOurWALWriter(t *testing.T) {
	holder := buildWALHolder(t)
	if holder == "" {
		t.Skip("no C compiler or SQLite source tree to build the reader")
	}
	path := filepath.Join(t.TempDir(), "x.db")
	db, err := Create(path, Options{PageSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	mustExecT(t, db, "PRAGMA journal_mode=wal")
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 100; i++ {
		if _, err := tx.ExecArgs("INSERT INTO t VALUES(?,?)", int64(i), "before"); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	db.Close()

	cmd := exec.Command(holder, path, "1")
	out := &lockedBuffer{}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(out.String(), "holding") {
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(out.String(), "holding") {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("the C reader did not start: %q", out.String())
	}
	w, err := Open(path)
	if err != nil {
		t.Fatalf("our open: %v", err)
	}
	// A WAL writer appends to the log, and the C reader keeps the snapshot its read mark
	// pins. Neither waits for the other.
	if _, err := w.Exec("INSERT INTO t VALUES(1000,'during')"); err != nil {
		w.Close()
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("our write was blocked by a C reader: %v", err)
	}
	mustExecT(t, w, "PRAGMA busy_timeout=10000")
	if _, err := w.Exec("INSERT INTO t VALUES(1001,'after')"); err != nil {
		w.Close()
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("our second write failed: %v", err)
	}
	w.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the C reader failed: %v\n%s", err, out.String())
	}
	want := "holding\nrows 100 100"
	if got := strings.TrimSpace(out.String()); got != want {
		t.Fatalf("the C reader saw:\n%s\nwant:\n%s", got, want)
	}
	// The result is consistent for both engines.
	ver, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ver.Close()
	if got := trimRows(queryText(t, ver, "SELECT count(*) FROM t")); got != "102" {
		t.Fatalf("row count = %q, want 102", got)
	}
	if got := trimRows(queryText(t, ver, "PRAGMA integrity_check")); got != "ok" {
		t.Fatalf("integrity_check = %q", got)
	}
	if got := runSQLite(t, path, "PRAGMA integrity_check;\nSELECT count(*) FROM t;\n"); got != "ok\n102\n" {
		t.Fatalf("C answered %q", got)
	}
}
