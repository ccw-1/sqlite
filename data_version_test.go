package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func dataVersion(t *testing.T, db *DB) string {
	t.Helper()
	rows, err := db.Query("PRAGMA data_version")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(rowsText(collect(t, rows)))
}

func TestDataVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dv.db")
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
	if got := dataVersion(t, db1); got != "1" {
		t.Fatalf("db1 initial: %q", got)
	}
	if got := dataVersion(t, db2); got != "1" {
		t.Fatalf("db2 initial: %q", got)
	}
	if _, err := db1.Exec("INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	if got := dataVersion(t, db1); got != "1" {
		t.Fatalf("db1 own commit: %q", got)
	}
	if got := dataVersion(t, db2); got != "2" {
		t.Fatalf("db2 external commit: %q", got)
	}
	if _, err := db2.Exec("INSERT INTO t VALUES (2)"); err != nil {
		t.Fatal(err)
	}
	if got := dataVersion(t, db2); got != "2" {
		t.Fatalf("db2 own commit: %q", got)
	}
	if got := dataVersion(t, db1); got != "2" {
		t.Fatalf("db1 external commit: %q", got)
	}
	rows, err := db1.Query("SELECT count(*) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "2" {
		t.Fatalf("db1 row count: %q", got)
	}
}

func TestDataVersionWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dvw.db")
	db1, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db1.Close()
	if _, err := db1.Exec("PRAGMA journal_mode=wal; CREATE TABLE t(a INT)"); err != nil {
		t.Fatal(err)
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if got := dataVersion(t, db1); got != "1" {
		t.Fatalf("db1 initial: %q", got)
	}
	if got := dataVersion(t, db2); got != "1" {
		t.Fatalf("db2 initial: %q", got)
	}
	if _, err := db1.Exec("INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	if got := dataVersion(t, db2); got != "2" {
		t.Fatalf("db2 external commit: %q", got)
	}
	if _, err := db2.Exec("INSERT INTO t VALUES (2)"); err != nil {
		t.Fatal(err)
	}
	if got := dataVersion(t, db1); got != "2" {
		t.Fatalf("db1 external commit: %q", got)
	}
	rows, err := db1.Query("SELECT count(*) FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(rowsText(collect(t, rows))); got != "2" {
		t.Fatalf("db1 row count: %q", got)
	}
}
