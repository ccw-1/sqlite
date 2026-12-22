package sqlite

import (
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSHMReadMarkRoundTrip takes a read mark on a region with no readers. The first free slot is
// used, the mark is written at its aReadMark index, and the header's mxFrame is what it holds.
func TestSHMReadMarkRoundTrip(t *testing.T) {
	frames := make(map[uint32]uint32)
	for f := uint32(1); f <= 10; f++ {
		frames[f] = f
	}
	raw, err := buildWALIndex(walIndexHeader{
		Version: walIndexVersion, IsInit: true, PageSize: 4096, MXFrame: 10, NPage: 10,
		Salt: [2]uint32{1, 2}, FrameCksum: [2]uint32{3, 4},
	}, frames)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "wal-index")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	m, err := acquireSHMReadMark(f)
	if err != nil {
		t.Fatal(err)
	}
	if m.slot != 1 || m.frame != 10 || m.minFrame != 1 {
		t.Fatalf("mark slot=%d frame=%d minFrame=%d", m.slot, m.frame, m.minFrame)
	}
	buf := make([]byte, 4)
	if _, err := f.ReadAt(buf, shmReadMarkBase+4); err != nil {
		t.Fatal(err)
	}
	if got := binary.NativeEndian.Uint32(buf); got != 10 {
		t.Fatalf("aReadMark[1]=%d, want 10", got)
	}
	if err := m.release(); err != nil {
		t.Fatal(err)
	}
}

// TestSHMReadMarkSharesWithC has the C library hold a WAL read transaction, then takes this
// engine's read mark on the same region. The mark C set is already at mxFrame, so the shared lock
// is taken on the same reader byte and both readers coexist.
func TestSHMReadMarkSharesWithC(t *testing.T) {
	holder := buildWALHolder(t)
	if holder == "" {
		t.Skip("no C compiler or SQLite source tree to build the holder")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.db")
	db, err := Create(src, Options{WAL: true})
	if err != nil {
		t.Fatal(err)
	}
	noSync(t, db)
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'a'),(2,'b')")
	path := filepath.Join(dir, "hold.db")
	cp := func(from, to string) {
		b, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cp(src, path)
	cp(src+"-wal", path+"-wal")
	db.Close()

	cmd := exec.Command(holder, path, "3", "read")
	out := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(out.String(), "holding") {
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(out.String(), "holding") {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("the C reader did not start: %q", out.String())
	}
	f, err := os.OpenFile(path+"-shm", os.O_RDWR, 0)
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatal(err)
	}
	defer f.Close()
	m, err := acquireSHMReadMark(f)
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("acquire: %v", err)
	}
	if m.frame == 0 || m.slot < 1 {
		t.Fatalf("mark slot=%d frame=%d", m.slot, m.frame)
	}
	t.Logf("took mark slot %d at frame %d beside the C reader", m.slot, m.frame)
	if err := m.release(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the C reader: %v\n%s", err, out.String())
	}
}

// TestQueryStreamHoldsAReadMark opens a WAL database this engine wrote while a C reader holds a
// transaction on it, and checks that a stream takes a read mark from the region the C library
// created and releases it on close. That is what keeps a C checkpointer from removing frames the
// stream reads.
func TestQueryStreamHoldsAReadMark(t *testing.T) {
	holder := buildWALHolder(t)
	if holder == "" {
		t.Skip("no C compiler or SQLite source tree to build the holder")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "stream.db")
	writer, err := Create(path, Options{WAL: true})
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	noSync(t, writer)
	mustExecT(t, writer, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, writer, "INSERT INTO t VALUES(1,'a'),(2,'b'),(3,'c')")
	// The C reader creates the -shm and holds a read transaction on the same WAL.
	cmd := exec.Command(holder, path, "3", "read")
	out := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(out.String(), "holding") {
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(out.String(), "holding") {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("the C reader did not start: %q", out.String())
	}
	db, err := Open(path)
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatal(err)
	}
	rows, err := db.QueryStream("SELECT a, b FROM t")
	if err != nil {
		db.Close()
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatal(err)
	}
	if rows.stream == nil || rows.stream.shmMark == nil {
		rows.Close()
		db.Close()
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatal("the stream took no read mark from the C library's -shm")
	}
	if rows.stream.shmMark.frame == 0 {
		t.Fatalf("read mark frame %d", rows.stream.shmMark.frame)
	}
	n := 0
	for rows.Next() {
		n++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("streamed %d rows, want 3", n)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the C reader: %v\n%s", err, out.String())
	}
}

// TestAStreamReadMarkStopsCCheckpoint proves the mark is what stops a C checkpoint. A C process
// holds the database open without a transaction, so its -shm stays mapped and it takes no read
// lock. A stream that takes a mark then makes TRUNCATE fail; a control stream opened before the
// region exists takes no mark, and the same checkpoint succeeds.
func TestAStreamReadMarkStopsCCheckpoint(t *testing.T) {
	holder := buildWALHolder(t)
	if holder == "" {
		t.Skip("no C compiler or SQLite source tree to build the holder")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.db")
	db, err := Create(src, Options{WAL: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	noSync(t, db)
	mustExecT(t, db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, db, "INSERT INTO t VALUES(1,'a'),(2,'b'),(3,'c')")
	cp := func(name string) string {
		path := filepath.Join(dir, name)
		for _, suf := range []string{"", "-wal"} {
			b, err := os.ReadFile(src + suf)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path+suf, b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return path
	}
	startIdle := func(path string) (*exec.Cmd, *lockedBuffer) {
		t.Helper()
		cmd := exec.Command(holder, path, "30", "idle")
		out := &lockedBuffer{}
		cmd.Stdout, cmd.Stderr = out, out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) && !strings.Contains(out.String(), "holding") {
			time.Sleep(20 * time.Millisecond)
		}
		if !strings.Contains(out.String(), "holding") {
			cmd.Process.Kill()
			cmd.Wait()
			t.Fatalf("the C holder did not start: %q", out.String())
		}
		return cmd, out
	}
	checkpoint := func(path string) string {
		t.Helper()
		return strings.TrimSpace(runSQLite(t, path, "PRAGMA wal_checkpoint(TRUNCATE);"))
	}

	// Marked: the stream opens after the C holder has built the region, so it takes a mark.
	marked := cp("marked.db")
	idle1, out1 := startIdle(marked)
	markedDB, err := Open(marked)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := markedDB.QueryStream("SELECT a, b FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if rows.stream == nil || rows.stream.shmMark == nil {
		rows.Close()
		markedDB.Close()
		idle1.Process.Kill()
		idle1.Wait()
		t.Fatal("the stream took no read mark")
	}
	rows.Next()
	walBefore, err := os.Stat(marked + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	blocked := checkpoint(marked)
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("stream after the checkpoint attempt: %v", err)
	}
	rows.Close()
	walAfter, err := os.Stat(marked + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	if walAfter.Size() != walBefore.Size() {
		t.Fatalf("the WAL changed from %d to %d under a marked stream", walBefore.Size(), walAfter.Size())
	}
	markedDB.Close()
	idle1.Process.Kill()
	idle1.Wait()

	// Control: the stream opens before the region exists, so it holds no mark.
	plain := cp("plain.db")
	plainDB, err := Open(plain)
	if err != nil {
		t.Fatal(err)
	}
	plainRows, err := plainDB.QueryStream("SELECT a, b FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if plainRows.stream != nil && plainRows.stream.shmMark != nil {
		t.Fatal("the control stream took a read mark with no region present")
	}
	plainRows.Next()
	idle2, out2 := startIdle(plain)
	control := checkpoint(plain)
	plainRows.Close()
	plainDB.Close()
	idle2.Process.Kill()
	idle2.Wait()
	_ = out1
	_ = out2
	t.Logf("checkpoint with the mark: %q; without it: %q", blocked, control)
	if blocked == control {
		t.Fatalf("the read mark made no difference to the checkpoint: both %q", blocked)
	}
}

// TestCheckpointWaitsForACReader: a checkpoint must not backfill or truncate the log while a C
// reader holds a read mark and its read lock. Without the -shm lock the whole-file lock would not
// exclude a WAL reader, so the checkpoint is refused and the C reader sees one stable snapshot.
func TestCheckpointWaitsForACReader(t *testing.T) {
	holder := buildWALHolder(t)
	if holder == "" {
		t.Skip("no C compiler or SQLite source tree to build the holder")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "cp.db")
	writer, err := Create(path, Options{WAL: true})
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	noSync(t, writer)
	mustExecT(t, writer, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)")
	mustExecT(t, writer, "INSERT INTO t VALUES(1,'a'),(2,'b'),(3,'c')")
	cmd := exec.Command(holder, path, "3", "read")
	out := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(out.String(), "holding") {
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(out.String(), "holding") {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("the C reader did not start: %q", out.String())
	}
	other, err := Open(path)
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatal(err)
	}
	defer other.Close()
	if err := other.Checkpoint(); err != ErrLocked && err != ErrBusy {
		t.Fatalf("checkpoint with a C reader: %v, want ErrLocked or ErrBusy", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the C reader: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "rows 3 3") {
		t.Fatalf("the C reader did not see a stable snapshot: %q", out.String())
	}
}
