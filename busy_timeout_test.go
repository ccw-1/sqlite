package sqlite

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestBusyTimeout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bt.db")
	db1, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db1.Close()
	if _, err := db1.Exec("CREATE TABLE t(a INT); INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if _, err := db1.Exec("PRAGMA locking_mode=exclusive"); err != nil {
		t.Fatal(err)
	}
	if _, err := db2.Exec("PRAGMA busy_timeout=500"); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		time.Sleep(40 * time.Millisecond)
		_, _ = db1.Exec("PRAGMA locking_mode=normal")
		close(done)
	}()
	start := time.Now()
	rows, err := db2.Query("SELECT a FROM t")
	if err != nil {
		t.Fatalf("busy wait did not acquire the lock: %v", err)
	}
	rows.Close()
	<-done
	if elapsed := time.Since(start); elapsed < 20*time.Millisecond {
		t.Fatalf("busy wait returned after %v", elapsed)
	}
	if _, err := db1.Exec("PRAGMA locking_mode=exclusive"); err != nil {
		t.Fatal(err)
	}
	if _, err := db2.Exec("PRAGMA busy_timeout=30"); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	if _, err := db2.Query("SELECT a FROM t"); !errors.Is(err, ErrLocked) {
		t.Fatalf("timeout query: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 15*time.Millisecond {
		t.Fatalf("timeout returned after %v", elapsed)
	}
	if _, err := db1.Exec("PRAGMA locking_mode=normal"); err != nil {
		t.Fatal(err)
	}
}
