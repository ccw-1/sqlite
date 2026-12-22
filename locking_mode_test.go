package sqlite

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestLockingModeExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lm.db")
	db1, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db1.Close()
	if _, err := db1.Exec("CREATE TABLE t(a INT)"); err != nil {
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
	rows, err := db1.Query("PRAGMA locking_mode")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "exclusive" {
		t.Fatalf("locking_mode: %q", got)
	}
	if _, err := db1.Exec("INSERT INTO t VALUES (1)"); err != nil {
		t.Fatalf("own insert under exclusive lock: %v", err)
	}
	if _, err := db2.Query("SELECT * FROM t"); !errors.Is(err, ErrLocked) {
		t.Fatalf("second connection under exclusive lock: %v", err)
	}
	if _, err := db1.Exec("PRAGMA locking_mode=normal"); err != nil {
		t.Fatal(err)
	}
	rows, err = db2.Query("SELECT a FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "1" {
		t.Fatalf("after normal mode: %q", got)
	}
}
