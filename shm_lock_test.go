package sqlite

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSHMLockBytesAreTheOnesCUses has the C library hold a WAL read transaction and checks the
// byte-range locks it takes in the -shm file: shared locks are compatible with ours, and the byte
// it holds is one of the five reader locks at index 3 and above. This is the protocol the pager
// would use instead of the whole-file lock, and it is checked before any reader depends on it.
func TestSHMLockBytesAreTheOnesCUses(t *testing.T) {
	locked := shmLockIndexesHeldByC(t, "read")
	if len(locked) != 1 || locked[0] < 3 {
		t.Fatalf("the C reader held bytes %v; want one reader lock at index 3 or above", locked)
	}
	t.Logf("the C reader held shm lock index %d", locked[0])
}

// TestSHMWriteLockByteIsTheOneCUses is the writer half: the C library holds a write transaction,
// so the byte this engine cannot take exclusively is the write lock at index 0.
func TestSHMWriteLockByteIsTheOneCUses(t *testing.T) {
	locked := shmLockIndexesHeldByC(t, "write")
	hasWrite := false
	for _, i := range locked {
		if i == 0 {
			hasWrite = true
		}
	}
	if !hasWrite {
		t.Fatalf("the C writer did not hold the write lock at index 0: %v", locked)
	}
	t.Logf("the C writer held shm lock indexes %v", locked)
}

// shmLockIndexesHeldByC starts the C holder in the given mode and returns every shm lock byte an
// exclusive lock cannot take.
func shmLockIndexesHeldByC(t *testing.T, mode string) []int {
	t.Helper()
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
	// The last close checkpoints and removes the log, so the holder gets a copy made while the
	// WAL exists.
	path := filepath.Join(dir, "hold.db")
	copy := func(from, to string) {
		b, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	copy(src, path)
	copy(src+"-wal", path+"-wal")
	db.Close()

	cmd := exec.Command(holder, path, "3", mode)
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
	var locked []int
	for i := 0; i < 8; i++ {
		// A reader's byte is a shared lock, so our shared lock is compatible. A writer holds
		// the write byte exclusively, so that one conflicts even for a shared lock.
		err := lockSHMByte(f, i, false)
		if i == 0 && mode == "write" {
			if err != ErrLocked {
				t.Fatalf("shared lock on the writer's byte: %v, want ErrLocked", err)
			}
		} else {
			if err != nil {
				t.Fatalf("shared lock on byte %d: %v", i, err)
			}
			if err := unlockSHMByte(f, i); err != nil {
				t.Fatalf("unlock byte %d: %v", i, err)
			}
		}
		err = lockSHMByte(f, i, true)
		if err == ErrLocked {
			locked = append(locked, i)
			continue
		}
		if err != nil {
			t.Fatalf("exclusive lock on byte %d: %v", i, err)
		}
		if err := unlockSHMByte(f, i); err != nil {
			t.Fatalf("unlock byte %d: %v", i, err)
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the C holder: %v\n%s", err, out.String())
	}
	return locked
}
