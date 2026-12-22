package sqlite

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestSameProcessWriteLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock.db")
	db1, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db1.Close()
	if _, err := db1.CreateTable("CREATE TABLE t(a INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	tx, err := db1.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db2.Begin(); !errors.Is(err, ErrLocked) {
		t.Fatalf("second writer: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	tx, err = db2.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
}

func TestCrossProcessWriteLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows cross-process lock is not implemented")
	}
	path := filepath.Join(t.TempDir(), "cross.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateTable("CREATE TABLE t(a INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	ready := path + ".ready"
	cmd := exec.Command(os.Args[0], "-test.run=TestLockHelperProcess")
	cmd.Env = append(os.Environ(), "SQLITE3_LOCK_HELPER="+path, "SQLITE3_LOCK_READY="+ready)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Kill()
		cmd.Wait()
		os.Remove(ready)
	}()
	for i := 0; i < 100; i++ {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(ready); err != nil {
		t.Fatal("helper did not become ready")
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if _, err := db2.Begin(); !errors.Is(err, ErrLocked) {
		t.Fatalf("cross-process writer: %v", err)
	}
	if _, err := db2.Query("SELECT count(*) FROM t"); !errors.Is(err, ErrLocked) {
		t.Fatalf("cross-process reader during write: %v", err)
	}
}

func TestCrossProcessReadLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows cross-process lock is not implemented")
	}
	path := filepath.Join(t.TempDir(), "readlock.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY); INSERT INTO t VALUES (1);"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	ready := path + ".ready"
	cmd := exec.Command(os.Args[0], "-test.run=TestLockHelperProcess")
	cmd.Env = append(os.Environ(), "SQLITE3_LOCK_HELPER="+path, "SQLITE3_LOCK_READY="+ready, "SQLITE3_LOCK_READ=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Kill()
		cmd.Wait()
		os.Remove(ready)
	}()
	for i := 0; i < 100; i++ {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(ready); err != nil {
		t.Fatal("helper did not become ready")
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if _, err := db2.Begin(); !errors.Is(err, ErrLocked) {
		t.Fatalf("writer during cross-process read: %v", err)
	}
}

func TestLockHelperProcess(t *testing.T) {
	path := os.Getenv("SQLITE3_LOCK_HELPER")
	if path == "" {
		t.Skip("helper process only")
	}
	db, err := Open(path)
	if err != nil {
		os.Exit(2)
	}
	if os.Getenv("SQLITE3_LOCK_READ") != "" {
		tab, err := db.Table("t")
		if err != nil {
			os.Exit(4)
		}
		err = db.ScanTable(tab, func(int64, []Value) error {
			os.WriteFile(os.Getenv("SQLITE3_LOCK_READY"), []byte("ready"), 0o644)
			time.Sleep(3 * time.Second)
			return nil
		})
		if err != nil {
			os.Exit(5)
		}
		db.Close()
		return
	}
	tx, err := db.Begin()
	if err != nil {
		os.Exit(3)
	}
	os.WriteFile(os.Getenv("SQLITE3_LOCK_READY"), []byte("ready"), 0o644)
	time.Sleep(3 * time.Second)
	tx.Rollback()
	db.Close()
}

func TestSameProcessReadBlocksWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rwlock.db")
	db1, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db1.Close()
	if _, err := db1.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY); INSERT INTO t VALUES (1);"); err != nil {
		t.Fatal(err)
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	tab, err := db1.Table("t")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- db1.ScanTable(tab, func(int64, []Value) error {
			close(started)
			<-release
			return nil
		})
	}()
	<-started
	if _, err := db2.Begin(); !errors.Is(err, ErrLocked) {
		t.Fatalf("writer during same-process read: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	tx, err := db2.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
}
